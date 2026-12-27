package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/xuanli27/octopus/internal/transformer/model"
)

// A mention in a message or a nested tool result is not a compaction request.
func isCompactV2(req *model.InternalLLMRequest) bool {
	if req.RawAPIFormat != model.APIFormatOpenAIResponse ||
		!bytes.Contains(req.RawInputItems, []byte("compaction_trigger")) && !bytes.Contains(req.RawInputItems, []byte(`\u`)) {
		return false
	}
	var items []struct{ Type string }
	if json.Unmarshal(req.RawInputItems, &items) != nil {
		return false
	}
	for _, item := range items {
		if item.Type == "compaction_trigger" {
			return true
		}
	}
	return false
}

// Use the same buffered HTTP exchange for downstream HTTP and WebSocket
// compaction. Never leak an ordinary text response before deciding to retry.
func (ra *relayAttempt) forwardCompactV2(ctx context.Context) (int, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(ra.rawBody, &fields); err != nil {
		return 0, err
	}
	if ra.internalRequest.IsOpenAIExactReplayRequest() {
		delete(fields, "previous_response_id")
		delete(fields, "conversation")
	}
	var input []json.RawMessage
	if err := json.Unmarshal(ra.internalRequest.RawInputItems, &input); err != nil {
		return 0, err
	}
	kept := input[:0]
	for _, raw := range input {
		var item struct{ Type string }
		if err := json.Unmarshal(raw, &item); err != nil {
			return 0, err
		}
		if item.Type != "compaction_trigger" {
			kept = append(kept, raw)
		}
	}
	kept = append(kept, json.RawMessage(`{"type":"compaction_trigger"}`))
	fields["input"], _ = json.Marshal(kept)
	fields["stream"] = json.RawMessage("true")
	fields["model"], _ = json.Marshal(ra.internalRequest.Model)
	body, err := json.Marshal(fields)
	if err != nil {
		return 0, err
	}
	call := compactCall{apiKeyID: ra.apiKeyID, model: ra.requestModel, mode: ra.channel.CompactMode, v2: true, attempt: ra}
	result, err := call.run(ctx, ra.channel, ra.usedKey.ChannelKey, body, ra.clientRequestHeaders())
	ra.metrics.startTransportCount(result.sent, ra.internalRequest.Model)
	if err != nil {
		ra.retryAfter = parseRetryAfter(result.header.Get("Retry-After"))
		return result.failureStatus(err), err
	}

	compact := result.compact
	actual := compact.Model
	if actual == "" {
		actual = ra.metrics.UpstreamRequestModel
	}
	ra.metrics.observe(actual)
	compact.Model = ra.requestModel
	compact.Object = "response"
	if compact.ID == "" {
		compact.ID = "resp_" + rand.Text()
	}
	if compact.CreatedAt == 0 {
		compact.CreatedAt = time.Now().Unix()
	}
	stream := ra.internalRequest.Stream != nil && *ra.internalRequest.Stream
	payload, err := compactWireResponse(compact, stream)
	if err != nil {
		return 0, err
	}
	ra.heartbeat.Hand()
	w := ra.getStreamWriter()
	if !w.Written() {
		copyProxyResponseHeaders(w.Header(), result.header)
		w.Header().Set("X-Octopus-Compact-Path", result.path())
		w.Header().Set("Content-Type", "application/json")
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("X-Accel-Buffering", "no")
		}
	}
	ra.metrics.SetFirstTokenTime(time.Now())
	ra.streamPayloadWritten.Store(true)
	if _, err := w.Write(payload); err != nil {
		return 0, err
	}
	w.Flush()
	ra.metrics.SetInternalResponse(compactResponseToInternalResponse(&result.compact), actual)
	ra.responseCollected.Store(true)
	return http.StatusOK, nil
}

// Codex consumes output_item.done and requires a terminal response id. Some
// providers return only a JSON snapshot. Rebuild the events exactly once.
func compactWireResponse(compact responsesCompactResponse, stream bool) ([]byte, error) {
	response := struct {
		responsesCompactResponse
		Status string `json:"status"`
	}{compact, "completed"}
	if !stream {
		return json.Marshal(response)
	}
	var buf bytes.Buffer
	event := func(kind string, fields map[string]any) error {
		fields["type"] = kind
		data, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		fmt.Fprintf(&buf, "event: %s\ndata: %s\n\n", kind, data)
		return nil
	}
	for i, item := range compact.Output {
		if err := event("response.output_item.done", map[string]any{"sequence_number": i, "output_index": i, "item": item}); err != nil {
			return nil, err
		}
	}
	if err := event("response.completed", map[string]any{"sequence_number": len(compact.Output), "response": response}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func restoreHTTPCompactInput(body []byte, keyID int) ([]byte, error) {
	if !mayContainCompactEnvelope(body) {
		return body, nil
	}
	var hdr struct{ Model string }
	if err := json.Unmarshal(body, &hdr); err != nil {
		return nil, err
	}
	return restoreCompactInput(body, keyID, hdr.Model)
}
