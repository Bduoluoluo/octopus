package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/xuanli27/octopus/internal/helper"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/protocol/shared"
)

// A model test explicitly chooses its path and bypasses the production cache.
// Scope encrypted summaries to the downstream key and public model, never to
// a particular upstream channel (which may change between turns).
type compactCall struct {
	apiKeyID int
	model    string
	mode     string
	v2       bool
	probe    bool
	attempt  *relayAttempt
	trace    *compactTrace
}

func (call compactCall) prepare(ctx context.Context, channel *model.Channel, key string, body []byte, headers http.Header) (*http.Request, error) {
	req, err := buildResponsesCompactRequest(ctx, channel, key, body)
	if err != nil {
		return nil, err
	}
	if call.v2 {
		req.URL.Path = strings.TrimSuffix(req.URL.Path, "/compact")
		if call.attempt != nil && call.attempt.internalRequest.Query != nil {
			req.URL.RawQuery = call.attempt.internalRequest.Query.Encode()
		}
	}
	if err := helper.ApplyParamOverride(req, channel.ParamOverride); err != nil {
		return nil, err
	}
	if channel.PromptSuffix != nil {
		if err := helper.ApplyPromptSuffix(req, channel.Type, *channel.PromptSuffix); err != nil {
			return nil, err
		}
	}
	copyProxyHeaders(headers, channel, req.Header)
	return req, nil
}

func (call compactCall) run(ctx context.Context, channel *model.Channel, key string, body []byte, headers http.Header) (compactResult, error) {
	req, err := call.prepare(ctx, channel, key, body, headers)
	if err != nil {
		return compactResult{}, err
	}
	sent, err := readOutboundRequestBody(req)
	if err != nil {
		return compactResult{}, err
	}
	var cfg struct{ Model string }
	if err := json.Unmarshal(sent, &cfg); err != nil {
		return compactResult{}, err
	}
	cacheKey := compactCacheKey{channel.ID, cfg.Model, call.v2}
	fingerprint := compactFingerprint(channel)
	auto := call.mode == "" || call.mode == model.CompactModeAuto
	var summaryReason string
	switch {
	case call.mode == model.CompactModeCompatible:
		summaryReason = "configured"
	case auto && cacheKey.unsupported(fingerprint):
		summaryReason = "cached_unsupported"
	default:
		if call.v2 {
			req.Header.Set("Accept", "text/event-stream")
			const beta = "X-Codex-Beta-Features"
			req.Header.Set(beta, mergeBetaHeader(req.Header.Get(beta), "remote_compaction_v2"))
		}
		result := compactResult{sent: sent, cacheKey: cacheKey}
		err = call.send(&result, channel, req, "")
		if err == nil {
			if auto {
				cacheKey.remember(fingerprint, true)
			}
			return result, nil
		}
		if ctx.Err() != nil || !compactUnsupported(result.status, err, call.v2) {
			return result, err
		}
		if auto || call.probe {
			cacheKey.remember(fingerprint, false)
		}
		if !auto {
			return result, err
		}
		summaryReason = "unsupported"
		if errors.Is(err, errNoCompaction) {
			summaryReason = "no_compaction"
		}
	}

	// Convert only before emitting any response content. Use the same
	// destination, mapped model, credentials and single application of suffix.
	summary, err := compactSummaryRequest(sent)
	if err != nil {
		return compactResult{summary: true}, err
	}
	fallback := req.Clone(ctx)
	fallback.URL.Path = strings.TrimSuffix(fallback.URL.Path, "/compact")
	fallback.Header.Set("Accept", "text/event-stream")
	const beta = "X-Codex-Beta-Features"
	features := strings.Split(fallback.Header.Get(beta), ",")
	fallback.Header.Del(beta)
	for _, feature := range features {
		feature = strings.TrimSpace(feature)
		if feature != "" && feature != "remote_compaction_v2" {
			fallback.Header.Set(beta, mergeBetaHeader(fallback.Header.Get(beta), feature))
		}
	}
	shared.SetRequestBody(fallback, summary)
	result := compactResult{sent: summary, summary: true}
	err = call.send(&result, channel, fallback, summaryReason)
	return result, err
}

var errNoCompaction = errors.New("completed response contained no usable compaction item")

func (call compactCall) send(r *compactResult, channel *model.Channel, req *http.Request, reason string) error {
	call.trace.beginCall(r.path(), reason)
	var response *http.Response
	var err error
	if call.attempt != nil {
		response, err = call.attempt.sendRequest(req)
	} else {
		response, err = sendCompactRequest(channel, req)
	}
	if err != nil {
		return fmt.Errorf("failed to send compact request: %w", err)
	}
	defer response.Body.Close()
	r.header, r.status = response.Header, response.StatusCode
	call.trace.headers(r.status)
	if r.status < 200 || r.status >= 300 {
		r.body, err = io.ReadAll(io.LimitReader(response.Body, 32<<10))
		if err != nil {
			return fmt.Errorf("read upstream error: %w", err)
		}
		return fmt.Errorf("upstream error: %d: %s", r.status, r.body)
	}
	switch {
	case r.summary || call.v2:
		// An ordinary answer, a partial stream and an actual compaction
		// can all start with HTTP 200. Inspect the complete result first.
		output, err := readCompactOutput(response, func() {
			call.attempt.stopFirstTokenTimer()
			call.trace.firstOutput()
		})
		if err != nil {
			if call.attempt != nil {
				if timeout := call.attempt.firstTokenTimeoutIfNeeded(req.Context(), err); timeout != nil {
					return timeout
				}
			}
			return err
		}
		call.attempt.stopFirstTokenTimer()
		call.trace.completed(len(output.Output) > 0)
		if r.summary {
			if err := output.wrapSummary(call); err != nil {
				return err
			}
		} else if err := output.validateNative(call.probe); err != nil {
			return err
		}
		r.body, err = json.Marshal(output.responsesCompactResponse)
		if err != nil {
			return err
		}
		r.header.Del("Content-Encoding")
		r.header.Del("ETag")
		r.header.Set("Content-Type", "application/json")
	default:
		r.body, err = io.ReadAll(response.Body)
		if err != nil {
			return err
		}
		if err := upstreamPayloadError(r.body, ""); err != nil {
			return err
		}
	}
	r.body = newCacheRatioOverride(channel).rewriteJSON(r.body)
	if err := json.Unmarshal(r.body, &r.compact); err != nil {
		return fmt.Errorf("invalid compact response: %w", err)
	}
	if !call.v2 && !r.summary {
		call.trace.completed(len(r.compact.Output) > 0)
	}
	if !call.v2 && !r.summary && !r.compact.hasCompaction() {
		if (r.compact.Object == "response" || r.compact.Object == "response.compaction") && r.compact.Output != nil {
			return errNoCompaction
		}
		return fmt.Errorf("%w: missing compaction item", ErrEmptyUpstreamResponse)
	}
	return nil
}
