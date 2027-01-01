package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/xuanli27/octopus/internal/relay/stream"
	"github.com/xuanli27/octopus/internal/transformer/model"
)

func upstreamPayloadError(data []byte, eventType string) error {
	// Most deltas have none of the error markers below. Escaped JSON keys
	// and values still require full decoding.
	if eventType != "error" && eventType != "response.failed" &&
		!bytes.Contains(data, []byte(`"error"`)) && !bytes.Contains(data, []byte(`failed"`)) &&
		!bytes.Contains(data, []byte(`"success"`)) && !bytes.Contains(data, []byte(`"message"`)) &&
		!bytes.Contains(data, []byte(`\u`)) {
		return nil
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(data, &payload) != nil {
		if eventType == "error" {
			return newUpstreamResponseError(model.ErrorDetail{Message: "upstream SSE error"}, 0)
		}
		return nil
	}
	var kind, status string
	_ = json.Unmarshal(payload["type"], &kind)
	_ = json.Unmarshal(payload["status"], &status)
	failed := kind == "error" || kind == "response.failed" || eventType == "error" || eventType == "response.failed" || status == "failed"
	if nested := payload["response"]; len(nested) > 0 && (strings.HasPrefix(kind, "response.") || strings.HasPrefix(eventType, "response.")) {
		if err := upstreamPayloadError(nested, ""); err != nil {
			return err
		}
	}
	raw := bytes.TrimSpace(payload["error"])
	if meaningfulUpstreamError(raw) {
		failed = true
	} else {
		raw = data
	}
	if bytes.Equal(bytes.TrimSpace(payload["success"]), []byte("false")) {
		failed = true
	}
	if !failed && len(payload["message"]) > 0 && len(payload["choices"]) == 0 && len(payload["output"]) == 0 && len(payload["content"]) == 0 && len(payload["candidates"]) == 0 {
		for _, field := range []string{"code", "status", "status_code"} {
			var code int
			if json.Unmarshal(payload[field], &code) == nil && code >= 400 && code <= 599 {
				failed = true
			}
		}
	}
	if !failed {
		return nil
	}
	var detail model.ErrorDetail
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) == nil && fields != nil {
		_ = json.Unmarshal(fields["message"], &detail.Message)
		_ = json.Unmarshal(fields["type"], &detail.Type)
		if json.Unmarshal(fields["code"], &detail.Code) != nil {
			detail.Code = string(fields["code"])
		}
	} else {
		_ = json.Unmarshal(raw, &detail.Message)
	}
	if detail.Message == "" {
		detail.Message = "upstream returned an error response"
	}
	code, _ := strconv.Atoi(detail.Code)
	if code == 0 {
		for _, field := range []string{"status", "status_code"} {
			var statusCode int
			if json.Unmarshal(payload[field], &statusCode) == nil && statusCode >= 400 && statusCode <= 599 {
				code = statusCode
			}
		}
	}
	return newUpstreamResponseError(detail, code)
}

func meaningfulUpstreamError(raw []byte) bool {
	var value any
	if len(raw) == 0 {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return true
	}
	switch value := value.(type) {
	case nil:
		return false
	case bool:
		return value
	case string:
		return strings.TrimSpace(value) != ""
	case json.Number:
		number, err := value.Float64()
		return err != nil || number != 0
	case map[string]any:
		return len(value) > 0
	case []any:
		return len(value) > 0
	default:
		return true
	}
}

func newUpstreamResponseError(detail model.ErrorDetail, code int) *model.ResponseError {
	message := strings.ToLower(detail.Message + " " + detail.Type + " " + detail.Code)
	if code < 400 || code > 599 {
		code = http.StatusBadGateway
		switch {
		case isUpstreamRateLimitError(message), strings.Contains(message, "resource_exhausted"):
			code = http.StatusTooManyRequests
		case strings.Contains(message, "overloaded"), strings.Contains(message, "unavailable"):
			code = http.StatusServiceUnavailable
		}
	}
	return &model.ResponseError{StatusCode: code, Detail: detail}
}

func streamEventHasContent(data []byte, eventType string) bool {
	if string(bytes.TrimSpace(data)) == "[DONE]" {
		return false
	}
	var payload struct {
		Type    string `json:"type"`
		ItemID  string `json:"item_id"`
		Choices []struct {
			Delta model.Message `json:"delta"`
		} `json:"choices"`
		Delta        json.RawMessage `json:"delta"`
		ContentBlock *struct {
			Type, Name, Text, Thinking, Data string
		} `json:"content_block"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return false
	}
	if payload.Type == "" {
		payload.Type = eventType
	}
	switch payload.Type {
	case "ping", "message_start", "content_block_stop", "response.created", "response.in_progress", "response.queued":
		return false
	case "message_stop", "message_delta":
		return false
	case "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed",
		"response.file_search_call.in_progress", "response.file_search_call.searching", "response.file_search_call.completed":
		// Some gateways omit output_item.added. A search with an item ID
		// is already visible tool activity and can take longer than TTFT.
		return strings.TrimSpace(payload.ItemID) != ""
	case "response.completed", "response.done", "response.incomplete", "response.output_item.done", "response.content_part.done",
		"response.content_part.added", "response.reasoning_summary_part.added", "response.reasoning_summary_part.done",
		"response.output_text.done", "response.refusal.done", "response.reasoning_text.done", "response.reasoning_summary_text.done":
		var output streamOutputPayload
		return json.Unmarshal(data, &output) == nil && output.hasContent()
	case "response.output_text.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta", "response.refusal.delta",
		"response.function_call_arguments.delta", "response.custom_tool_call_input.delta", "response.output_audio.delta", "response.audio.delta",
		"response.output_audio_transcript.delta", "response.audio_transcript.delta", "response.code_interpreter_call_code.delta":
		var delta string
		if json.Unmarshal(payload.Delta, &delta) != nil {
			return false
		}
		if strings.HasSuffix(payload.Type, ".function_call_arguments.delta") || strings.HasSuffix(payload.Type, ".custom_tool_call_input.delta") {
			return delta != ""
		}
		return strings.TrimSpace(delta) != ""
	case "content_block_delta":
		var delta struct {
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
		}
		if json.Unmarshal(payload.Delta, &delta) != nil {
			return false
		}
		return strings.TrimSpace(delta.Text) != "" || strings.TrimSpace(delta.Thinking) != "" || strings.TrimSpace(delta.PartialJSON) != ""
	case "content_block_start":
		if payload.ContentBlock == nil {
			return false
		}
		block := payload.ContentBlock
		return strings.TrimSpace(block.Text) != "" || strings.TrimSpace(block.Thinking) != "" || strings.TrimSpace(block.Data) != "" ||
			((block.Type == "tool_use" || block.Type == "server_tool_use") && strings.TrimSpace(block.Name) != "")
	case "response.output_item.added":
		// Some providers include the first text in an added item. Empty
		// placeholders must still allow failover on a later upstream error.
		// Tool-specific output can be a string or object instead of an
		// array. Only message and reasoning items need a content scan.
		var event struct {
			Item struct{ Type, ID, Name string } `json:"item"`
		}
		if json.Unmarshal(data, &event) != nil {
			return false
		}
		item := event.Item
		if item.Type == "message" || item.Type == "reasoning" {
			var output streamOutputPayload
			return json.Unmarshal(data, &output) == nil && output.Item.hasContent()
		}
		return item.Type != "" && (item.ID != "" || item.Name != "")
	}
	for _, choice := range payload.Choices {
		if choiceHasDeliveredContent(&model.Choice{Delta: &choice.Delta}) || choice.Delta.Refusal != "" ||
			strings.TrimSpace(choice.Delta.GetReasoningContent()) != "" {
			return true
		}
	}
	if len(payload.Choices) > 0 {
		return false
	}
	var gemini struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text         string `json:"text"`
					FunctionCall *struct {
						Name string `json:"name"`
					} `json:"functionCall"`
					InlineData *struct {
						Data string `json:"data"`
					} `json:"inlineData"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if json.Unmarshal(data, &gemini) != nil {
		return false
	}
	for _, candidate := range gemini.Candidates {
		for _, part := range candidate.Content.Parts {
			if strings.TrimSpace(part.Text) != "" || (part.FunctionCall != nil && strings.TrimSpace(part.FunctionCall.Name) != "") || (part.InlineData != nil && strings.TrimSpace(part.InlineData.Data) != "") {
				return true
			}
		}
	}
	return false
}

type streamOutputPayload struct {
	Type     string                `json:"type"`
	ID       string                `json:"id"`
	Text     string                `json:"text"`
	Refusal  string                `json:"refusal"`
	Name     string                `json:"name"`
	Response *streamOutputPayload  `json:"response"`
	Item     *streamOutputPayload  `json:"item"`
	Part     *streamOutputPayload  `json:"part"`
	Content  []streamOutputPayload `json:"content"`
	Output   []streamOutputPayload `json:"output"`
	Summary  []streamOutputPayload `json:"summary"`
}

func (payload *streamOutputPayload) hasContent() bool {
	if payload == nil {
		return false
	}
	if strings.TrimSpace(payload.Text) != "" || strings.TrimSpace(payload.Refusal) != "" {
		return true
	}
	if (payload.Type == "function_call" || payload.Type == "custom_tool_call") && payload.Name != "" {
		return true
	}
	if (payload.Type == "web_search_call" || payload.Type == "file_search_call") && strings.TrimSpace(payload.ID) != "" {
		return true
	}
	if payload.Response.hasContent() || payload.Item.hasContent() || payload.Part.hasContent() {
		return true
	}
	for _, items := range [][]streamOutputPayload{payload.Content, payload.Output, payload.Summary} {
		for _, item := range items {
			if item.hasContent() {
				return true
			}
		}
	}
	return false
}

func guardedStreamTransform(transform stream.StreamTransform, framed bool) stream.StreamTransform {
	var pending [][]byte
	pendingSize := 0
	started := false
	return func(ctx context.Context, data []byte) ([]byte, error) {
		// The decoder still checks upstream errors on every frame. Once the
		// preamble is released, there is no reason to inspect content twice.
		if started && transform != nil {
			return transform(ctx, data)
		}
		ready := false
		if framed {
			for frame, err := range streamFrames(data) {
				if err != nil {
					return nil, err
				}
				if err := upstreamPayloadError(frame.Data, frame.Event); err != nil {
					return nil, err
				}
				ready = ready || streamEventHasContent(frame.Data, frame.Event) || streamEventHasCompletion(frame.Data, frame.Event)
			}
		} else {
			if err := upstreamPayloadError(data, ""); err != nil {
				return nil, err
			}
			ready = streamEventHasContent(data, "") || streamEventHasCompletion(data, "")
		}
		if !started && !ready {
			pendingSize += len(data)
			if pendingSize > 1024*1024 {
				return nil, fmt.Errorf("upstream stream preamble exceeds 1 MiB")
			}
			pending = append(pending, bytes.Clone(data))
			return nil, nil
		}
		started = true
		if len(pending) == 0 && transform != nil {
			return transform(ctx, data)
		}
		pending = append(pending, data)
		var output bytes.Buffer
		for _, part := range pending {
			if transform != nil {
				converted, err := transform(ctx, part)
				if err != nil {
					return nil, err
				}
				output.Write(converted)
			} else {
				output.Write(part)
			}
		}
		pending = nil
		return output.Bytes(), nil
	}
}

func streamEventHasCompletion(data []byte, eventType string) bool {
	var payload struct {
		Type    string `json:"type"`
		Choices []struct {
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return false
	}
	if payload.Type != "" {
		eventType = payload.Type
	}
	switch eventType {
	case "message_stop", "response.completed", "response.done", "response.incomplete":
		return true
	}
	for _, choice := range payload.Choices {
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			return true
		}
	}
	return false
}
