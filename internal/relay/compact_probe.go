package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xuanli27/octopus/internal/helper"
	"github.com/xuanli27/octopus/internal/model"
)

type CompactProbeResult struct {
	helper.TestModelResult
	CompactPath string `json:"compact_path"`
}

// ProbeCompact validates one native V2 exchange using the selected source key.
func ProbeCompact(ctx context.Context, ch *model.Channel, name string, index int) (*CompactProbeResult, error) {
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
	call := compactCall{v2: true, probe: true}
	body, err := json.Marshal(map[string]any{
		"model":        name,
		"stream":       true,
		"store":        false,
		"instructions": "You are a helpful assistant.",
		"input": []any{
			map[string]any{
				"type":    "message",
				"role":    "user",
				"content": []map[string]string{{"type": "input_text", "text": "The notebook is blue."}},
			},
			map[string]string{"type": "compaction_trigger"},
		},
	})
	if err != nil {
		return nil, err
	}
	start := time.Now()
	result, err := call.run(ctx, ch, key, body, nil)
	probe := &CompactProbeResult{
		TestModelResult: helper.TestModelResult{Model: name, StatusCode: result.status},
		CompactPath:     compactPathNative,
	}
	if err != nil {
		probe.Error = fmt.Sprintf("%.512s", strings.ReplaceAll(err.Error(), key, "[redacted]"))
	}
	probe.DelayMS = time.Since(start).Milliseconds()
	return probe, nil
}
