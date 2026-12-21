package openairesponses

import (
	"encoding/json"
	"github.com/xuanli27/octopus/internal/transformer/model"
)

type Usage struct {
	Fields            model.ProtocolFields `json:"-"`
	InputTokens       int64                `json:"input_tokens"`
	InputTokenDetails struct {
		CacheWriteDetails *model.CacheWriteDetails `json:"cache_write_tokens_details,omitempty"`
		ImageTokens       int64                    `json:"image_tokens,omitempty"`
		// CacheWriteTokens is the number of input tokens written to the prompt cache.
		CacheWriteTokens    int64 `json:"cache_write_tokens"`
		CacheCreationTokens int64 `json:"cache_creation_tokens,omitempty"`
		WriteCachedTokens   int64 `json:"write_cached_tokens,omitempty"`
		// CachedTokens is the number of input tokens retrieved from the prompt cache.
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens       int64 `json:"output_tokens"`
	OutputTokenDetails struct {
		ImageTokens     int64 `json:"image_tokens,omitempty"`
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
	TotalTokens int64 `json:"total_tokens"`
}

func (usage *Usage) UnmarshalJSON(body []byte) error {
	type plain Usage
	var decoded plain
	if err := json.Unmarshal(body, &decoded); err != nil {
		return err
	}
	if err := json.Unmarshal(body, &decoded.Fields); err != nil {
		return err
	}
	*usage = Usage(decoded)
	return nil
}

func (usage Usage) MarshalJSON() ([]byte, error) {
	type plain Usage
	body, err := json.Marshal(plain(usage))
	if err != nil {
		return nil, err
	}
	var fields model.ProtocolFields
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	for key, raw := range usage.Fields {
		switch key {
		case "input_tokens_details", "output_tokens_details":
			var original, current model.ProtocolFields
			if err := json.Unmarshal(raw, &original); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(fields[key], &current); err != nil {
				return nil, err
			}
			for name, value := range original {
				if _, exists := current[name]; !exists {
					current[name] = value
				}
			}
			fields[key], err = json.Marshal(current)
			if err != nil {
				return nil, err
			}
		default:
			if _, exists := fields[key]; !exists {
				fields[key] = raw
			}
		}
	}
	return json.Marshal(fields)
}

func (usage *Usage) ToLLMUsage() *model.Usage {
	if usage == nil {
		return nil
	}

	result := &model.Usage{
		PromptTokens:     usage.InputTokens,
		CompletionTokens: usage.OutputTokens,
		TotalTokens:      usage.TotalTokens,
	}

	write := max(usage.InputTokenDetails.CacheWriteTokens, usage.InputTokenDetails.CacheCreationTokens, usage.InputTokenDetails.WriteCachedTokens)
	if usage.InputTokenDetails.CachedTokens > 0 || write > 0 || usage.InputTokenDetails.ImageTokens > 0 {
		result.PromptTokensDetails = &model.PromptTokensDetails{
			CachedTokens:      usage.InputTokenDetails.CachedTokens,
			WriteCachedTokens: write,
			CacheWriteDetails: usage.InputTokenDetails.CacheWriteDetails,
			ImageTokens:       usage.InputTokenDetails.ImageTokens,
		}
	}

	if usage.OutputTokenDetails.ReasoningTokens > 0 || usage.OutputTokenDetails.ImageTokens > 0 {
		result.CompletionTokensDetails = &model.CompletionTokensDetails{
			ReasoningTokens: usage.OutputTokenDetails.ReasoningTokens,
			ImageTokens:     usage.OutputTokenDetails.ImageTokens,
		}
	}

	return result
}
