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
)

type compactCall struct {
	v2      bool
	probe   bool
	attempt *relayAttempt
	trace   *compactTrace
}

func (call compactCall) prepare(ctx context.Context, channel *model.Channel, key string, body []byte, headers http.Header) (*http.Request, error) {
	req, err := buildNativeJSONRequest(ctx, channel, key, compactPath, body)
	if err != nil {
		return nil, err
	}
	if call.v2 {
		helper.SetSSERequestHeaders(req.Header)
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
	if call.v2 {
		req.Header.Set("Accept", "text/event-stream")
		const beta = "X-Codex-Beta-Features"
		req.Header.Set(beta, mergeBetaHeader(req.Header.Get(beta), "remote_compaction_v2"))
	}
	result := compactResult{sent: sent}
	err = call.send(&result, channel, req)
	return result, err
}

var errNoCompaction = errors.New("completed response contained no usable compaction item")

func (call compactCall) send(r *compactResult, channel *model.Channel, req *http.Request) error {
	call.trace.beginCall()
	var response *http.Response
	var err error
	if call.attempt != nil {
		response, err = call.attempt.sendRequest(req)
	} else {
		response, err = sendNativeJSONRequest(channel, req)
	}
	if err != nil {
		return fmt.Errorf("failed to send compact request: %w", err)
	}
	defer response.Body.Close()
	if call.v2 {
		helper.DecodeSSEGzip(response)
	}
	r.header, r.status = response.Header, response.StatusCode
	call.trace.headers(r.status)
	if r.status < 200 || r.status >= 300 {
		r.body, err = io.ReadAll(io.LimitReader(response.Body, 32<<10))
		if err != nil {
			return fmt.Errorf("read upstream error: %w", err)
		}
		return fmt.Errorf("upstream error: %d: %s", r.status, r.body)
	}
	if call.v2 {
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
		if err := output.validateNative(call.probe); err != nil {
			return err
		}
		r.body, err = json.Marshal(output.responsesCompactResponse)
		if err != nil {
			return err
		}
		r.header.Del("Content-Encoding")
		r.header.Del("ETag")
		r.header.Set("Content-Type", "application/json")
	} else {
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
	if !call.v2 {
		call.trace.completed(len(r.compact.Output) > 0)
		if !r.compact.hasCompaction() {
			return errNoCompaction
		}
	}
	return nil
}
