package relay

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/server/resp"
)

var (
	inFlightBodyBytes atomic.Int64
	errBodyTooLarge   = errors.New("request body exceeds the relay body budget")
	errBodyBudgetBusy = errors.New("relay request body budget is busy, retry later")
)

// A reservation covers the raw inbound body for the entire relay, including
// retries and streaming. It is not an upper bound on the Go process heap.
type relayBody struct {
	source   io.Reader
	limit    int64
	reserved int64
	received int64
}

func (b *relayBody) reserve(size int64) error {
	if b.limit == 0 || size <= b.reserved {
		return nil
	}
	if size > b.limit {
		return errBodyTooLarge
	}
	extra := size - b.reserved
	for {
		used := inFlightBodyBytes.Load()
		if used > b.limit-extra {
			return errBodyBudgetBusy
		}
		if inFlightBodyBytes.CompareAndSwap(used, used+extra) {
			b.reserved = size
			return nil
		}
	}
}

func (b *relayBody) release() {
	if b.reserved != 0 {
		inFlightBodyBytes.Add(-b.reserved)
	}
	*b = relayBody{}
}

// Chunked HTTP bodies and WebSocket frames have no reliable length up front.
func (b *relayBody) Read(buf []byte) (int, error) {
	n, err := b.source.Read(buf)
	b.received += int64(n)
	if reserveErr := b.reserve(b.received); reserveErr != nil {
		return 0, reserveErr
	}
	return n, err
}

func (b *relayBody) read(source io.Reader, contentLength int64) ([]byte, error) {
	mb, err := op.SettingGetInt(model.SettingKeyRelayBodyBudgetMB)
	if err != nil || mb < 0 {
		mb = 128
	}
	b.limit = int64(mb) << 20
	b.source = source
	if err := b.reserve(contentLength); err != nil {
		return nil, err
	}
	// Avoid growing and recopying common JSON payloads. Large untrusted
	// lengths only reserve budget, they never trigger an upfront allocation.
	if contentLength > 0 && contentLength <= 1<<20 {
		buf := bytes.NewBuffer(make([]byte, 0, int(contentLength)+bytes.MinRead))
		_, err := buf.ReadFrom(b)
		return buf.Bytes(), err
	}
	return io.ReadAll(b)
}

func (b *relayBody) readHTTP(c *gin.Context) ([]byte, error) {
	data, err := b.read(c.Request.Body, c.Request.ContentLength)
	if err == nil {
		return data, nil
	}
	b.release()
	if err != errBodyTooLarge && err != errBodyBudgetBusy {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return nil, err
	}
	status := http.StatusRequestEntityTooLarge
	if err == errBodyBudgetBusy {
		status = http.StatusServiceUnavailable
		c.Header("Retry-After", "1")
	}
	// HTTP/1 clients can still be writing when we reject a large upload.
	// Closing with unread TCP data may reset the socket before they see the
	// status. Flush first, then briefly discard in-flight bytes without
	// buffering the body. Never prompt a waiting client to start uploading.
	if c.Request.ProtoMajor == 1 && c.Request.Header.Get("Expect") == "" {
		control := http.NewResponseController(c.Writer)
		if control.EnableFullDuplex() == nil && control.SetReadDeadline(time.Now().Add(250*time.Millisecond)) == nil {
			c.Header("Connection", "close")
			resp.Error(c, status, err.Error())
			c.Writer.Flush()
			_, _ = io.Copy(io.Discard, c.Request.Body)
			return nil, err
		}
	}
	resp.Error(c, status, err.Error())
	return nil, err
}
