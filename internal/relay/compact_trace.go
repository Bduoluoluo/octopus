package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/xuanli27/octopus/internal/model"
)

var (
	errDownstreamWrite   = errors.New("downstream write failed")
	errCompactIncomplete = errors.New("compact stream ended before completion")
	errCompactCanceled   = errors.New("upstream canceled compaction")
)

// The request goroutine owns the trace. The early heartbeat writes its own
// counters until finish joins it, including on cancellation and failover.
type compactTrace struct {
	model.RelayLogCompact
	start     time.Time
	heartbeat *earlyHeartbeat
}

func (m *RelayMetrics) startCompact(v2 bool, transport string, heartbeat *earlyHeartbeat) {
	m.compact = &compactTrace{
		start: m.StartTime, heartbeat: heartbeat,
		RelayLogCompact: model.RelayLogCompact{
			V2: v2, Transport: transport, Stage: "preparing",
			Calls: []model.CompactUpstreamCall{},
		},
	}
}

func (t *compactTrace) offset(at time.Time) *int64 {
	ms := at.Sub(t.start).Milliseconds()
	return &ms
}

func (t *compactTrace) beginCall(path, reason string) {
	if t == nil { // Capability probes have no relay log.
		return
	}
	t.Stage = "waiting_for_headers"
	t.Calls = append(t.Calls, model.CompactUpstreamCall{
		Path: path, Reason: reason, StartedMS: time.Since(t.start).Milliseconds(),
	})
}

func (t *compactTrace) headers(status int) {
	if t == nil {
		return
	}
	call := &t.Calls[len(t.Calls)-1]
	call.Status = status
	call.HeadersMS = t.offset(time.Now())
	t.Stage = "waiting_for_output"
	if status < 200 || status >= 300 {
		t.Stage = "reading_error"
	}
}

func (t *compactTrace) firstOutput() {
	if t == nil {
		return
	}
	call := &t.Calls[len(t.Calls)-1]
	call.FirstOutputMS = t.offset(time.Now())
	t.Stage = "waiting_for_completion"
}

func (t *compactTrace) completed(hasOutput bool) {
	if t == nil {
		return
	}
	call := &t.Calls[len(t.Calls)-1]
	call.CompletedMS = t.offset(time.Now())
	// A JSON response or a terminal snapshot can be the only output.
	if hasOutput && call.FirstOutputMS == nil {
		call.FirstOutputMS = call.CompletedMS
	}
	t.Stage = "validating"
}

func (t *compactTrace) finish(ctx context.Context, err error) {
	if h := t.heartbeat; h != nil {
		h.Stop()
		// The saved metadata must not keep the request context alive.
		t.heartbeat = nil
		t.HeartbeatCount = h.count
		if !h.first.IsZero() {
			t.FirstHeartbeatMS = t.offset(h.first)
		}
	}
	if err == nil {
		return
	}
	var timeout net.Error
	switch {
	case errors.Is(err, errDownstreamWrite):
		t.Failure = "downstream_write_failed"
	case isFirstTokenTimeout(ctx, err):
		t.Failure = "first_token_timeout"
	case isRequestTimeout(ctx, err):
		t.Failure = "request_timeout"
	case isLocalRelayBudgetExceeded(ctx, err):
		t.Failure = "local_budget_exceeded"
	case errors.Is(err, errCompactCanceled):
		t.Failure = "upstream_canceled"
	case isClientCancellation(ctx, err):
		t.Failure = "downstream_canceled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Failure = "downstream_deadline"
		}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		t.Failure = "unknown_cancellation"
	case errors.Is(err, errCompactIncomplete), errors.Is(err, io.ErrUnexpectedEOF):
		t.Failure = "upstream_incomplete"
	case errors.As(err, &timeout) && timeout.Timeout():
		t.Failure = "upstream_timeout"
	case t.Stage == "validating":
		t.Failure = "invalid_result"
	default:
		t.Failure = "upstream_error"
	}
}

// A write failure is terminal even if Write returns zero. HTTP headers or
// some WebSocket frames may already have been committed. A successful flush
// only describes what the server observed.
func (m *RelayMetrics) writeCompact(ctx context.Context, w StreamWriter, payload []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	t := m.compact
	t.Stage = "writing_response"
	t.WriteStarted = true
	start := time.Now()
	n, err := w.Write(payload)
	written := n > 0 || (t.Transport == "websocket" && w.Written())
	if written {
		t.DownstreamFirstOutputMS = t.offset(start)
		if t.V2 {
			m.SetFirstTokenTime(start)
		}
	}
	if err == nil && n != len(payload) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = flushDownstream(w)
	}
	if err != nil {
		return written, fmt.Errorf("%w: %w", errDownstreamWrite, err)
	}
	t.WriteSucceeded = true
	t.Stage = "completed"
	return true, nil
}
