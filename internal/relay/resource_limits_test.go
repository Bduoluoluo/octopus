package relay

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	llm "github.com/xuanli27/octopus/internal/transformer/model"
)

func TestRelayBodyBudgetAcrossChunkedAndKnownBodies(t *testing.T) {
	setupRelayTestDB(t)
	if err := op.SettingSetInt(model.SettingKeyRelayBodyBudgetMB, 1); err != nil {
		t.Fatal(err)
	}
	var held relayBody
	defer held.release()
	const size = 1 << 20
	payload := strings.Repeat("x", size)
	if data, err := held.read(strings.NewReader(payload), size); err != nil || len(data) != size {
		t.Fatalf("exact limit: bytes %d err %v", len(data), err)
	}
	for _, tc := range []struct {
		length int64
		want   int
	}{{-1, 503}, {1, 503}, {size + 1, 413}} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("x"))
		c.Request.ContentLength = tc.length
		var other relayBody
		_, err := other.readHTTP(c)
		other.release()
		if err == nil || recorder.Code != tc.want || tc.want == 503 && recorder.Header().Get("Retry-After") == "" {
			t.Fatalf("size %d: response %d, err %v", tc.length, recorder.Code, err)
		}
	}
	held.release()
	if _, err := held.read(strings.NewReader(payload+"a"), -1); !errors.Is(err, errBodyTooLarge) {
		t.Fatalf("chunked limit: %v", err)
	}
	held.release()
	if outstanding := inFlightBodyBytes.Load(); outstanding != 0 {
		t.Fatalf("%d bytes held after release", outstanding)
	}
	if err := op.SettingSetInt(model.SettingKeyRelayBodyBudgetMB, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := held.read(strings.NewReader(payload+"a"), -1); err != nil {
		t.Fatal(err)
	}
}

func TestRejectedUploadReturnsStatusBeforeClosingHTTP1(t *testing.T) {
	setupRelayTestDB(t)
	if err := op.SettingSetInt(model.SettingKeyRelayBodyBudgetMB, 1); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.POST("/upload", func(c *gin.Context) {
		var body relayBody
		defer body.release()
		_, _ = body.readHTTP(c)
	})
	server := httptest.NewServer(router)
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	response, err := client.Post(server.URL+"/upload", "application/json", strings.NewReader(strings.Repeat("x", 2<<20)))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	message, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusRequestEntityTooLarge || !response.Close ||
		!strings.Contains(string(message), errBodyTooLarge.Error()) {
		t.Fatalf("rejected upload returned %d, close=%t, body=%q, err=%v", response.StatusCode, response.Close, message, err)
	}
}

func TestHTTPReplayPreservesBranchesAcrossEviction(t *testing.T) {
	setupRelayTestDB(t)
	resetResponsesReplayStore()
	defer resetResponsesReplayStore()
	previousLimit, err := op.SettingGetInt(model.SettingKeyResponsesReplayMaxMB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.SettingSetInt(model.SettingKeyResponsesReplayMaxMB, previousLimit); err != nil {
			t.Error(err)
		}
	})
	if err := op.SettingSetInt(model.SettingKeyResponsesReplayMaxMB, 1); err != nil {
		t.Fatal(err)
	}
	const name = "gpt-5.4"
	save := func(id string, state *wsConversationState, text string) {
		req := &llm.InternalLLMRequest{Model: name}
		req.SetOpenAIRawInputItems(json.RawMessage(`[{"role":"user","content":"` + text + `"}]`))
		if state == nil {
			state = &wsConversationState{}
		} else {
			req = state.BuildReplayRequest(req)
			if req == nil {
				t.Fatal("could not merge continuation")
			}
		}
		response := &llm.InternalLLMResponse{ID: id, RawResponsesOutputItems: json.RawMessage(`[{"type":"message","id":"` + id + `"}]`)}
		saveHTTPReplayTurn(1, 2, name, state, req, response, time.Hour)
	}
	load := func(id string) *wsConversationState {
		return loadResponsesReplayState(1, 2, name, id)
	}
	root := strings.Repeat("x", 600<<10)
	save("first", nil, root)
	save("left", load("first"), "left-key")
	save("right", load("first"), "right-key")
	left, right := load("left"), load("right")
	if left == nil || right == nil || left.httpWindow.parent == nil || left.httpWindow.parent != right.httpWindow.parent {
		t.Fatal("branches should fit in one MiB by sharing the immutable prefix")
	}
	if len(left.Transcript) != 0 || !strings.Contains(string(left.ReplayWindowItems), "left-key") || strings.Contains(string(right.ReplayWindowItems), "left-key") {
		t.Fatal("unexpected duplicate or cross-branch history")
	}
	// Keep a request in flight while all cached ancestors are evicted.
	save("another", nil, strings.Repeat("y", 500<<10))
	if load("first") != nil || load("left") != nil || load("another") == nil {
		t.Fatal("expected eviction of old entries")
	}
	save("next", left, "new-turn")
	next := load("next")
	if next == nil || !json.Valid(next.ReplayWindowItems) || !strings.Contains(string(next.ReplayWindowItems), root) ||
		!strings.Contains(string(next.ReplayWindowItems), "left-key") || load("another") != nil {
		t.Fatal("evicted parent was not recharged and restored correctly")
	}
	if err := op.SettingSetInt(model.SettingKeyResponsesReplayMaxMB, 0); err != nil {
		t.Fatal(err)
	}
	if load("next") != nil {
		t.Fatal("disabled cache returned old history")
	}
}

func TestLogBodyPolicyAndUpstreamUsage(t *testing.T) {
	ctx := setupRelayTestDB(t)
	for _, tc := range []struct {
		mode          string
		success, save bool
	}{{"metadata", true, false}, {"metadata", false, false}, {"errors", true, false}, {"errors", false, true}, {"full", true, true}} {
		if err := op.SettingSetString(model.SettingKeyRelayLogContent, tc.mode); err != nil {
			t.Fatal(err)
		}
		payload := []byte(`{"model":"gpt-5.5","service_tier":"fast","input":"test-body"}`)
		m := NewRelayMetrics(0, "alias", payload, nil)
		m.startTransportCount(payload, "ignored")
		m.transportCount = func() int { t.Fatal("provider usage must skip local estimation"); return 0 }
		m.SetInternalResponse(&llm.InternalLLMResponse{Model: "gpt-5.5", ID: "response", Usage: &llm.Usage{PromptTokens: 100, CompletionTokens: 10}}, "gpt-5.5")
		var err error
		var attempts []model.ChannelAttempt
		if !tc.success {
			err = errors.New(strings.Repeat("用户", 2000))
			attempts = []model.ChannelAttempt{{Msg: err.Error()}}
		}
		m.saveLog(ctx, tc.success, err, time.Second, attempts, 1, "channel")
		logs, listErr := op.RelayLogList(ctx, nil, nil, nil, 1, 1)
		if listErr != nil || len(logs) != 1 {
			t.Fatalf("list: %v, got %d", listErr, len(logs))
		}
		got := logs[0]
		if (got.RequestContent != "") != tc.save || (got.ResponseContent != "") != tc.save {
			t.Fatalf("unexpected content under policy %s success %v", tc.mode, tc.success)
		}
		if got.BillingTier != "fast" || got.BillingModel != "gpt-5.5" || got.Cost <= 0 || got.InputTokens != 100 || got.TransportInputTokens != nil {
			t.Fatalf("missing billing metadata: %+v", got)
		}
		if !tc.success && (len(got.Error) > logErrorLimit || !utf8.ValidString(got.Error) || len(got.Attempts[0].Msg) > logErrorLimit || attempts[0].Msg != err.Error()) {
			t.Fatal("diagnostics were not safely truncated")
		}
	}
	m := NewRelayMetrics(0, "gpt-5.4", nil, nil)
	m.transportCount = func() int { return 42 }
	response := &llm.InternalLLMResponse{Usage: &llm.Usage{CompletionTokens: 8}}
	m.SetInternalResponse(response, "gpt-5.4")
	if m.Stats.InputToken != 42 || m.Stats.OutputToken != 8 || response.Usage.PromptTokens != 0 {
		t.Fatal("missing usage fallback changed the provider response")
	}
}
