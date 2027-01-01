package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	dbmodel "github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/relay/stream"
	"github.com/xuanli27/octopus/internal/server/resp"
	"github.com/xuanli27/octopus/internal/utils/log"
	"github.com/xuanli27/octopus/internal/utils/safe"
)

type earlyHeartbeat struct {
	ctx        context.Context
	cancel     context.CancelCauseFunc
	stopWriter context.CancelFunc
	done       chan struct{}
	headerSet  atomic.Bool
	// Only read these fields after Stop has joined the writer.
	first    time.Time
	count    int
	writeErr error
}

func startEarlyHeartbeat(c *gin.Context, isStream bool) *earlyHeartbeat {
	if !isStream || c == nil {
		return nil
	}
	interval := streamHeartbeatInterval()
	delay, err := op.SettingGetInt(dbmodel.SettingKeySSEPreStreamHeartbeatDelay)
	if err != nil || interval <= 0 || delay <= 0 {
		return nil
	}

	// Handing the writer to the stream must not cancel its upstream HTTP
	// read. Only a failed heartbeat or request teardown cancels that read.
	upstream, cancel := context.WithCancelCause(c.Request.Context())
	ctx, stopWriter := context.WithCancel(upstream)
	h := &earlyHeartbeat{ctx: upstream, cancel: cancel, stopWriter: stopWriter, done: make(chan struct{})}
	safe.Go("relay-early-heartbeat", func() {
		defer close(h.done)
		timer := time.NewTimer(time.Duration(delay) * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}

		// This goroutine owns the writer until Hand or Stop has returned.
		w := c.Writer
		stream.SetSSEHeaders(w.Header())
		w.WriteHeader(http.StatusOK)
		h.headerSet.Store(true)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			if err := writeSSEHeartbeat(w); err != nil {
				log.Debugf("early heartbeat write failed: %v", err)
				h.writeErr = err
				cancel(h.writeErr)
				return
			}
			if h.count == 0 {
				h.first = time.Now()
			}
			h.count++
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
			}
		}
	})
	return h
}

func (h *earlyHeartbeat) Hand() {
	if h == nil {
		return
	}
	h.stopWriter()
	<-h.done
}

func (h *earlyHeartbeat) Stop() {
	if h == nil {
		return
	}
	h.Hand()
	h.cancel(nil)
}

func (h *earlyHeartbeat) HeaderWritten() bool {
	return h != nil && h.headerSet.Load()
}

func (h *earlyHeartbeat) FlushOrError(c *gin.Context, statusCode int, message string) {
	// Wait before choosing the response format. The first heartbeat could
	// otherwise commit SSE while we are writing a JSON error.
	h.Stop()
	w := c.Writer
	headers := w.Header()
	sse := strings.HasPrefix(headers.Get("Content-Type"), "text/event-stream")
	if !w.Written() || !sse {
		// The stream processor prepares headers before receiving the first
		// event. A failed attempt can still return an ordinary HTTP error.
		if sse {
			headers.Del("Content-Type")
			headers.Del("Cache-Control")
			headers.Del("Connection")
			headers.Del("X-Accel-Buffering")
		}
		resp.Error(c, statusCode, message)
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"code":    statusCode,
		"message": message,
	})
	_, _ = w.WriteString("event: error\ndata: ")
	_, _ = w.Write(payload)
	_, _ = w.WriteString("\n\n")
	w.Flush()
}

func streamHeartbeatInterval() time.Duration {
	interval, err := op.SettingGetInt(dbmodel.SettingKeySSEHeartbeatInterval)
	if err != nil || interval <= 0 {
		return 0
	}
	return time.Duration(interval) * time.Second
}

func newStreamHeartbeatTicker() (*time.Ticker, <-chan time.Time) {
	interval := streamHeartbeatInterval()
	if interval <= 0 {
		return nil, nil
	}
	ticker := time.NewTicker(interval)
	return ticker, ticker.C
}

func writeSSEHeartbeat(writer StreamWriter) error {
	_, err := stream.WriteAndFlush(writer, []byte(":\n\n"))
	return err
}
