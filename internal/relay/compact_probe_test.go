package relay

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
)

func TestCompactProbeVerifiesIndependentNextTurn(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		name       string
		compatible bool
		success    bool
		count      int32
	}{
		{"native", false, true, 2},
		{"summary", true, true, 2},
		{"wrong answer", true, false, 2},
		{"native replay failed", false, false, 2},
		{"unsupported", false, false, 1},
		{"snapshot only", false, false, 1},
		{"ignored trigger", false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var code string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				assert.Equal(t, "/v1/responses", r.URL.Path)
				assert.Equal(t, "Bearer chosen", r.Header.Get("Authorization"))
				assert.Equal(t, "value", r.Header.Get("X-Example"))
				assert.Equal(t, 1, strings.Count(string(body), "suffix"))
				assert.Contains(t, string(body), `"service_tier":"priority"`)
				if calls.Add(1) == 1 {
					match := regexp.MustCompile(`next turn: ([a-zA-Z0-9]+)`).FindSubmatch(body)
					if len(match) != 2 {
						t.Error("missing randomized code")
						w.WriteHeader(400)
						return
					}
					code = string(match[1])
					assert.Equal(t, !tc.compatible, strings.Contains(string(body), "compaction_trigger"))
					switch tc.name {
					case "unsupported":
						http.Error(w, "unsupported compaction_trigger", 400)
					case "snapshot only":
						io.WriteString(w, `{"id":"resp","status":"completed","output":[{"type":"compaction","encrypted_content":"abc"}]}`)
					case "ignored trigger":
						writeCompactV2Events(w, compactV2Answer)
					case "native", "native replay failed":
						writeCompactV2Events(w, `{"type":"compaction","encrypted_content":"opaque"}`)
					default:
						writeCompactV2Events(w, fmt.Sprintf(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Preserved fact %s"}]}`, code))
					}
					return
				}
				assert.NotContains(t, string(body), "Remember this")
				assert.NotContains(t, string(body), "compaction_trigger")
				assert.NotContains(t, string(body), compactEnvelopePrefix)
				if tc.compatible {
					assert.Contains(t, string(body), "Preserved fact "+code)
				} else {
					assert.Contains(t, string(body), "opaque")
					assert.NotContains(t, string(body), code)
				}
				answer := code
				if !tc.success {
					answer = "not the right code"
				}
				writeCompactV2Events(w, fmt.Sprintf(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}`, answer))
			}))
			defer server.Close()
			suffix := " [suffix]"
			override := `{"service_tier":"priority"}`
			ch := &model.Channel{ID: 91, Type: outbound.OutboundTypeOpenAIResponse,
				BaseUrls: []model.BaseUrl{{URL: server.URL + "/v1"}}, Keys: []model.ChannelKey{{ChannelKey: "ignored"}, {ChannelKey: "chosen"}},
				CustomHeader: []model.CustomHeader{{}, {HeaderKey: "X-Example", HeaderValue: "value"}}, PromptSuffix: &suffix, ParamOverride: &override}
			ck := compactCacheKey{ch.ID, "name", true}
			ck.remember(compactFingerprint(ch), tc.name != "native replay failed" && tc.name != "native")
			probe, err := ProbeCompact(t.Context(), ch, "name", 1, tc.compatible)
			require.NoError(t, err)
			require.Equal(t, tc.count, calls.Load())
			require.Equal(t, tc.success, probe.Error == "", "%+v", probe)
			require.Equal(t, tc.compatible, probe.CompactPath == "summary")
			require.Equal(t, tc.name == "unsupported" || tc.name == "ignored trigger" || tc.name == "native replay failed", ck.unsupported(compactFingerprint(ch)))
			if tc.success {
				require.Contains(t, probe.Output, " → ")
			}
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

func TestCompactSummaryRequestKeepsContextWithoutTools(t *testing.T) {
	raw, err := compactSummaryRequest([]byte(`{"model":"x","instructions":"Be careful","input":[{"type":"additional_tools","tools":[]},{"type":"message","role":"user","content":"a"},{"type":"configuration_update"},{"type":"compaction_trigger"}],"tools":[{"type":"web_search"}],"text":{"format":{"type":"json_object"}},"store":true}`))
	require.NoError(t, err)
	var req map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &req))
	require.JSONEq(t, `[{"type":"message","role":"user","content":"a"}]`, string(req["input"]))
	require.NotContains(t, req, "tools")
	require.NotContains(t, req, "text")
	require.Equal(t, "false", string(req["store"]))
	require.Contains(t, string(req["instructions"]), "Be careful")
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
	answer, err := out.text()
	require.NoError(t, err)
	require.Equal(t, "first second", answer)
}
