package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
)

func TestCompactProbeMakesOneNativeRequest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		success bool
	}{
		{"native", 200, true},
		{"unsupported", 400, false},
		{"snapshot only", 200, false},
		{"ignored trigger", 200, false},
		{"missing checkpoint", 200, false},
		{"missing completion", 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				assert.Equal(t, "/v1/responses", r.URL.Path)
				assert.Equal(t, "Bearer chosen", r.Header.Get("Authorization"))
				assert.Equal(t, "value", r.Header.Get("X-Example"))
				assert.Equal(t, 1, strings.Count(string(body), "suffix"))
				assert.Contains(t, string(body), `"service_tier":"priority"`)
				assert.EqualValues(t, 1, calls.Add(1))
				assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
				assert.Equal(t, "identity", r.Header.Get("Accept-Encoding"))
				assert.Contains(t, r.Header.Get("X-Codex-Beta-Features"), "remote_compaction_v2")
				assert.Equal(t, 1, strings.Count(string(body), "compaction_trigger"))
				assert.NotContains(t, string(body), "verification code")
				switch tc.name {
				case "unsupported":
					http.Error(w, "unsupported compaction_trigger", 400)
				case "snapshot only":
					io.WriteString(w, `{"id":"resp","status":"completed","output":[{"type":"compaction","encrypted_content":"abc"}]}`)
				case "ignored trigger":
					writeCompactV2Events(w, compactV2Answer)
				case "missing checkpoint":
					writeCompactV2Events(w, `{"type":"compaction","encrypted_content":""}`)
				case "missing completion":
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, checkpointEvent)
				default:
					writeCompactV2Events(w, `{"type":"compaction","encrypted_content":"opaque"}`)
				}
			}))
			defer server.Close()
			suffix := " [suffix]"
			override := `{"service_tier":"priority"}`
			ch := &model.Channel{ID: 91, Type: outbound.OutboundTypeOpenAIResponse,
				BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}}, Keys: []model.ChannelKey{{ChannelKey: "ignored"}, {ChannelKey: "chosen"}},
				CustomHeader: []model.CustomHeader{{}, {HeaderKey: "X-Example", HeaderValue: "value"}}, PromptSuffix: &suffix, ParamOverride: &override}
			probe, err := ProbeCompact(t.Context(), ch, "name", 1)
			require.NoError(t, err)
			require.EqualValues(t, 1, calls.Load())
			require.Equal(t, tc.status, probe.StatusCode)
			require.Equal(t, tc.success, probe.Error == "", "%+v", probe)
			require.Equal(t, "native", probe.CompactPath)
			require.Empty(t, probe.Output)
		})
	}
}

func TestCompactOutputRejectsInvalidSSE(t *testing.T) {
	for _, stream := range []string{
		`{"type":"response.failed","response":{"error":{"message":"failure"}}}`,
		`{"type":"response.incomplete"}`,
		`{"type":"response.completed","response":null}`,
		`{"type":"response.refusal.done"}`,
		`{"type":"response.output_text.delta","delta":"partial"}`,
		`{"type":"response.completed","response":{"status":"incomplete"}}`,
	} {
		resp := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + stream + "\n\ndata: [DONE]\n\n"))}
		_, err := readCompactOutput(resp, nil)
		require.Error(t, err)
	}
}

func TestCompactStreamsStopFirstTokenTimerOnce(t *testing.T) {
	var calls int
	stream := "data: " + `{"type":"response.output_text.delta","delta":"first "}` + "\n\n" +
		"data: " + `{"type":"response.output_text.delta","delta":"second"}` + "\n\n" +
		"data: " + `{"type":"response.completed","response":{"id":"ok","status":"completed"}}` + "\n\n"
	resp := &http.Response{Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream))}
	out, err := readCompactOutput(resp, func() { calls++ })
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.ErrorIs(t, out.validateNative(true), errNoCompaction)
}
