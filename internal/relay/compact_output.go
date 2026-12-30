package relay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/tmaxmax/go-sse"
)

const maxCompactResponse = 8 << 20

// Prefer item.done records over a duplicate or missing terminal snapshot.
type compactOutput struct {
	responsesCompactResponse
	Status         string
	done           []json.RawMessage
	completedEvent bool
}

func readCompactOutput(resp *http.Response, onFirstToken func()) (*compactOutput, error) {
	out := new(compactOutput)
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxCompactResponse+1))
		if err != nil {
			return nil, err
		}
		if len(body) > maxCompactResponse {
			return nil, errors.New("compact response too large")
		}
		return out.complete(body, false)
	}
	remaining := maxCompactResponse
	for event, err := range sse.Read(resp.Body, &sse.ReadConfig{MaxEventSize: maxCompactResponse}) {
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(event.Data) == "[DONE]" {
			break
		}
		if event.Data == "" && event.Type != "error" {
			continue
		}
		remaining -= len(event.Data)
		if remaining < 0 {
			return nil, errors.New("compact stream too large")
		}
		data := []byte(event.Data)
		if err := upstreamPayloadError(data, event.Type); err != nil {
			return nil, err
		}
		var frame struct {
			Type                  string
			Delta, Item, Response json.RawMessage
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			return nil, err
		}
		if frame.Type == "" {
			frame.Type = event.Type
		}
		switch frame.Type {
		case "response.output_item.done":
			if !bytes.HasPrefix(bytes.TrimSpace(frame.Item), []byte("{")) {
				return nil, errors.New("missing completed output item")
			}
			out.done = append(out.done, frame.Item)
		case "response.output_text.delta":
			var text string
			if err := json.Unmarshal(frame.Delta, &text); err != nil {
				return nil, err
			}
			if text == "" {
				continue
			}
		case "response.cancelled", "response.canceled":
			return nil, errCompactCanceled
		case "response.incomplete":
			return nil, errCompactIncomplete
		case "response.failed", "error", "response.refusal.delta", "response.refusal.done":
			return nil, fmt.Errorf("compact request failed: %s", frame.Type)
		case "response.completed", "response.done":
			out.completedEvent = frame.Type == "response.completed"
			return out.complete(frame.Response, true)
		default:
			continue
		}
		if onFirstToken != nil {
			onFirstToken()
			onFirstToken = nil
		}
	}
	return nil, errCompactIncomplete
}

func (out *compactOutput) complete(body []byte, stream bool) (*compactOutput, error) {
	if !bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
		return nil, errors.New("missing completed response object")
	}
	if err := upstreamPayloadError(body, ""); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return nil, err
	}
	switch out.Status {
	case "cancelled", "canceled":
		return nil, errCompactCanceled
	case "incomplete":
		return nil, errCompactIncomplete
	}
	if out.Status != "completed" && !(out.Status == "" && (stream || out.Object == "response.compaction")) {
		return nil, fmt.Errorf("compact request did not complete (status %q)", out.Status)
	}
	if len(out.done) > 0 {
		out.Output = out.done
	}
	return out, nil
}

func (out *compactOutput) validateNative(probe bool) error {
	count := 0
	for _, raw := range out.Output {
		var item struct {
			Type      string
			Encrypted string `json:"encrypted_content"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return err
		}
		if item.Type == "compaction" || item.Type == "compaction_summary" {
			if strings.TrimSpace(item.Encrypted) == "" {
				return errNoCompaction
			}
			count++
		}
	}
	if count == 0 {
		return errNoCompaction
	}
	if count != 1 {
		return fmt.Errorf("expected one compaction item, got %d", count)
	}
	if probe && (!out.completedEvent || len(out.done) == 0 || strings.TrimSpace(out.ID) == "") {
		return errors.New("native V2 requires response.output_item.done and response.completed with an id")
	}
	return nil
}
