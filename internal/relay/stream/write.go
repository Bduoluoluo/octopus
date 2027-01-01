package stream

import (
	"errors"
	"fmt"
	"io"
	"net/http"
)

// ErrDownstreamWrite separates client delivery failures from upstream
// failures. Retrying a write on another channel could duplicate the turn.
var ErrDownstreamWrite = errors.New("downstream write failed")

// SetSSEHeaders applies equally to early heartbeats and the first payload.
func SetSSEHeaders(headers http.Header) {
	headers.Set("Content-Type", "text/event-stream")
	headers.Set("Cache-Control", "no-cache, no-transform")
	headers.Set("Connection", "keep-alive")
	headers.Set("X-Accel-Buffering", "no")
}

// WriteAndFlush publishes a complete event or heartbeat before the next read.
func WriteAndFlush(w StreamWriter, data []byte) (int, error) {
	n, err := w.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = flush(w)
	}
	if err != nil {
		return n, fmt.Errorf("%w: %w", ErrDownstreamWrite, err)
	}
	return n, nil
}

func flush(w StreamWriter) error {
	if f, ok := w.(interface{ FlushError() error }); ok {
		return f.FlushError()
	}
	// Gin's Flush hides network errors. Write already committed the
	// headers, so use the underlying HTTP writer when available.
	if wrapped, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
		err := http.NewResponseController(wrapped.Unwrap()).Flush()
		if !errors.Is(err, http.ErrNotSupported) {
			return err
		}
	}
	w.Flush()
	return nil
}
