package relay

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/xuanli27/octopus/internal/helper"
	"github.com/xuanli27/octopus/internal/model"
)

type CompactProbeResult struct {
	helper.TestModelResult
	CompactPath string `json:"compact_path"`
}

// ProbeCompact uses a random fact in the first request. The follow-up gets
// only the returned checkpoint, never the original message or its answer.
func ProbeCompact(ctx context.Context, ch *model.Channel, name string, index int, compatible bool) (*CompactProbeResult, error) {
	if ch == nil || !supportsResponsesCompact(ch.Type) {
		return nil, errors.New("remote compaction requires an OpenAI Responses channel")
	}
	if strings.TrimSpace(ch.GetBaseUrl()) == "" {
		return nil, errors.New("no valid base url")
	}
	if index < 0 || index >= len(ch.Keys) {
		return nil, errors.New("key_index out of range")
	}
	key := strings.TrimSpace(ch.Keys[index].ChannelKey)
	if key == "" {
		return nil, errors.New("selected key is empty")
	}
	call := compactCall{model: name, mode: model.CompactModeNative, v2: true, probe: true}
	if compatible {
		call.mode = model.CompactModeCompatible
	}
	code := rand.Text()[:10]
	input := []any{
		compactProbeMessage("Remember this exact Octopus verification code for the next turn: " + code),
		map[string]string{"type": "compaction_trigger"},
	}
	body, err := compactProbeBody(name, input)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	result, err := call.run(ctx, ch, key, body, nil)
	probe := &CompactProbeResult{
		TestModelResult: helper.TestModelResult{Model: name, StatusCode: result.status},
		CompactPath:     result.path(),
	}
	if err == nil {
		var answer string
		probe.StatusCode, answer, err = verifyCompactProbe(ctx, ch, key, name, result.compact.Output)
		if err == nil {
			probe.Output = fmt.Sprintf("%s → %.256s", code, answer)
			if answer != code {
				err = errors.New("compaction verification code mismatch")
			} else if !compatible {
				// Only a verified replay can clear an earlier negative observation.
				result.cacheKey.remember(compactFingerprint(ch), true)
			}
		}
		if err != nil {
			err = fmt.Errorf("follow-up: %w", err)
		}
	}
	if err != nil {
		probe.Error = fmt.Sprintf("%.512s", strings.ReplaceAll(err.Error(), key, "[redacted]"))
	}
	probe.DelayMS = time.Since(start).Milliseconds()
	return probe, nil
}

func compactProbeMessage(text string) any {
	return map[string]any{"type": "message", "role": "user", "content": []map[string]string{{"type": "input_text", "text": text}}}
}

func compactProbeBody(name string, input []any) ([]byte, error) {
	return json.Marshal(map[string]any{"model": name, "input": input, "stream": true, "store": false,
		"instructions": "Keep verification codes verbatim. When asked to recall a code, reply with only the exact code."})
}

func verifyCompactProbe(ctx context.Context, ch *model.Channel, key, name string, output []json.RawMessage) (int, string, error) {
	// Codex replays only the compaction item. Never include retained user
	// messages here: doing so would make an empty checkpoint pass the test.
	var input []any
	for _, raw := range output {
		var item struct{ Type string }
		if json.Unmarshal(raw, &item) == nil && (item.Type == "compaction" || item.Type == "compaction_summary") {
			input = append(input, raw)
		}
	}
	input = append(input, compactProbeMessage("What was the Octopus verification code? Reply with the code only."))
	body, err := compactProbeBody(name, input)
	if err != nil {
		return 0, "", err
	}
	body, err = restoreCompactInput(body, 0, name)
	if err != nil {
		return 0, "", err
	}
	req, err := (compactCall{v2: true}).prepare(ctx, ch, key, body, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := sendCompactRequest(ch, req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= 300 {
		return resp.StatusCode, "", fmt.Errorf("upstream returned HTTP %d", resp.StatusCode)
	}
	out, err := readCompactOutput(resp, nil)
	if err != nil {
		return resp.StatusCode, "", err
	}
	answer, err := out.text()
	return resp.StatusCode, answer, err
}
