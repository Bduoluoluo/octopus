package relay

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/conf"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/relay/balancer"
	"github.com/xuanli27/octopus/internal/server/middleware"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
)

type searchFixture struct {
	engine *gin.Engine
	group  *model.Group
	key    *model.APIKey
}

func newSearchFixture(t *testing.T) *searchFixture {
	t.Helper()
	t.Chdir(t.TempDir())
	ctx := setupRelayTestDB(t)
	t.Cleanup(func() {
		searchSessions.Lock()
		clear(searchSessions.entries)
		searchSessions.order.Init()
		searchSessions.Unlock()
	})
	route, err := op.RouteGroupCreate("codex", ctx)
	require.NoError(t, err)
	group := &model.Group{Name: "alias", Mode: model.GroupModeFailover, RouteGroupID: route.ID}
	require.NoError(t, op.GroupCreate(group, ctx))
	key := &model.APIKey{APIKey: "sk-" + conf.APP_NAME + "-search-test", Name: "client", Enabled: true, RouteGroupID: route.ID, SupportedModels: "alias"}
	require.NoError(t, op.APIKeyCreate(key, ctx))
	engine := gin.New()
	engine.POST("/v1/alpha/search", middleware.APIKeyAuth(), middleware.RequireJSON(), HandleAlphaSearch)
	return &searchFixture{engine, group, key}
}

func (f *searchFixture) send(body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.key.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Originator", "codex_cli_rs")
	req.Header.Set("X-Codex-Turn-Metadata", `{"turn_id":"a"}`)
	req.Header.Set("User-Agent", "codex-test")
	req.Header.Set("Version", "1.2.3")
	req.Header.Set("Cookie", "sid=client-session")
	req.Header.Set("Session_ID", "private-session")
	req.Header.Set("X-Codex-Turn-State", "private-state")
	req.Header.Set("OpenAI-Beta", "responses=experimental")
	rec := httptest.NewRecorder()
	f.engine.ServeHTTP(rec, req)
	return rec
}

func TestAlphaSearchWebRunRoundTrip(t *testing.T) {
	f := newSearchFixture(t)
	const body = `{"id":"thread-a", "model":"alias","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"recent conversation"}]}],"commands":{"search_query":[{"q":"octopus","domains":["example.org"]}],"literature_search_query":[{"q":"biology","recency":30}],"image_query":[{"q":"ocean"}],"response_length":"long"},"settings":{"external_web_access":"live","filters":{"allowed_domains":["example.org"]}},"max_output_tokens":12000,"future":{"model":"alias","n":9007199254740993}}`
	const output = `{"output":"found turn0search0\n第二行", "encrypted_output":"opaque","results":[{"ref_id":"turn0search0","url":"https://example.org/","future":{"model":"alias","n":9007199254740993}}]}`
	captured := make(chan *http.Request, 2)
	bodies := make(chan string, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		bodies <- string(data)
		captured <- r
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "upstream-id")
		w.Header().Set("Set-Cookie", "sid=upstream")
		io.WriteString(w, output)
	}))
	defer upstream.Close()
	channel := addKeyFailoverChannel(t, f.group, upstream.URL, 1, "source")
	_, err := op.ChannelUpdate(&model.ChannelUpdateRequest{
		ID: channel.ID, PromptSuffix: stringPtr("chat-only"), ParamOverride: stringPtr(`{"temperature":0.7,"store":true}`),
		CustomHeader: &[]model.CustomHeader{
			{HeaderKey: "X-Route", HeaderValue: "configured"},
			{HeaderKey: "OpenAI-Beta", HeaderValue: "responses=experimental"},
			{HeaderKey: "X-OpenAI-Internal-Codex-Responses-Lite", HeaderValue: "1"},
		},
	}, t.Context())
	require.NoError(t, err)

	rec := f.send(body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, output, rec.Body.String())
	require.Equal(t, "upstream-id", rec.Header().Get("X-Request-Id"))
	require.Empty(t, rec.Header().Get("Set-Cookie"))
	require.Empty(t, rec.Header().Get("X-Octopus-Compact-Path"))
	r := <-captured
	require.Equal(t, "POST", r.Method)
	require.Equal(t, "/v1/alpha/search", r.URL.RequestURI())
	require.Equal(t, strings.Replace(body, `"model":"alias"`, `"model":"gpt-4o-mini"`, 1), <-bodies)
	for name, value := range map[string]string{
		"Authorization": "Bearer source", "Originator": "codex_cli_rs", "X-Codex-Turn-Metadata": `{"turn_id":"a"}`,
		"User-Agent": "codex-test", "Version": "1.2.3", "X-Route": "configured", "Content-Type": "application/json", "Accept": "application/json",
	} {
		require.Equal(t, value, r.Header.Get(name), name)
	}
	for _, name := range []string{"Cookie", "Session_ID", "X-Codex-Turn-State", "OpenAI-Beta", "X-Api-Key", "X-OpenAI-Internal-Codex-Responses-Lite"} {
		require.Empty(t, r.Header.Get(name), name)
	}
	stats := op.StatsAPIKeyGet(f.key.ID)
	require.EqualValues(t, 1, stats.RequestSuccess)
	require.Zero(t, stats.InputToken)
	require.Zero(t, stats.OutputToken)
	require.InDelta(t, 0.01, stats.InputCost+stats.OutputCost, 1e-10)
	got, err := op.ChannelGet(channel.ID, t.Context())
	require.NoError(t, err)
	require.InDelta(t, 0.01, got.Keys[0].TotalCost, 1e-10)
	logs, err := op.RelayLogList(t.Context(), nil, nil, nil, 1, 1)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Empty(t, logs[0].RequestContent)
	require.Empty(t, logs[0].ResponseContent)
	require.Nil(t, logs[0].Compact)
	require.Nil(t, logs[0].TransportInputTokens)
	require.Equal(t, "web_search", logs[0].BillingModel)
	require.Equal(t, "per_call", logs[0].BillingTier)

	require.NoError(t, op.SettingSetString(model.SettingKeyRelayLogContent, "full"))
	const follow = `{"model":"alias","id":"thread-a","commands":{"open":[{"ref_id":"turn0search0","lineno":12}],"click":[{"ref_id":"turn0search0","id":7}],"find":[{"ref_id":"turn0search0","pattern":"abc"}],"screenshot":[{"ref_id":"turn0open0","pageno":0}]},"store":false,"prompt_cache_key":"omit","prompt_cache_retention":"24h","stream":false}`
	rec = f.send(follow)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.JSONEq(t, strings.Replace(strings.Split(follow, `,"store"`)[0]+"}", "alias", "gpt-4o-mini", 1), <-bodies)
	logs, err = op.RelayLogList(t.Context(), nil, nil, nil, 1, 1)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Contains(t, logs[0].RequestContent, "turn0search0")
	require.Equal(t, output, logs[0].ResponseContent)
	require.Zero(t, inFlightBodyBytes.Load())
}

func TestAlphaSearchRejectsInvalidAndIncompatibleRequests(t *testing.T) {
	f := newSearchFixture(t)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1); w.WriteHeader(200) }))
	defer server.Close()
	channel := addKeyFailoverChannel(t, f.group, server.URL, 1, "upstream")
	for _, body := range []string{`{}`, `[]`, `{"model":"alias"`, `{"model":" "}`, `{"model":1}`, `{"model":"forbidden"}`, `{"model":"alias","stream":true}`} {
		require.Equal(t, 400, f.send(body).Code, body)
	}
	require.NoError(t, op.SettingSetInt(model.SettingKeyRelayBodyBudgetMB, 1))
	require.Equal(t, 413, f.send(strings.Repeat("x", 1<<20+1)).Code)
	chat := outbound.OutboundTypeOpenAIChat
	_, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: channel.ID, Type: &chat}, t.Context())
	require.NoError(t, err)
	rec := f.send(`{"model":"alias","commands":{"open":[{"ref_id":"https://example.org/"}]}}`)
	require.Equal(t, 503, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "OpenAI Responses")
	require.Zero(t, hits.Load())
	require.Zero(t, inFlightBodyBytes.Load())
}

func TestAlphaSearchFailoverAndReferenceAffinity(t *testing.T) {
	f := newSearchFixture(t)
	var first, second atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer primary":
			first.Add(1)
			http.Error(w, "unsupported", 404)
		case "Bearer secondary":
			second.Add(1)
			io.WriteString(w, `{"model":"gpt-4o-mini","output":"turn0search0","results":[{"model":"gpt-4o-mini"}]}`)
		default:
			t.Error("unexpected key")
		}
	}))
	defer server.Close()
	channel := addKeyFailoverChannel(t, f.group, server.URL, 1, "primary", "secondary")
	require.NoError(t, op.SettingSetInt(model.SettingKeyCircuitBreakerThreshold, 1))
	balancer.SetSticky(f.key.ID, "alias", channel.ID, channel.Keys[0].ID)
	for _, command := range []string{`{"search_query":[{"q":"ocean"}]}`, `{"open":[{"ref_id":"turn0search0"}]}`} {
		rec := f.send(`{"model":"alias","id":"session-b","commands":` + command + "}")
		require.Equal(t, 200, rec.Code, rec.Body.String())
		require.JSONEq(t, `{"model":"alias","output":"turn0search0","results":[{"model":"gpt-4o-mini"}]}`, rec.Body.String())
	}
	require.EqualValues(t, 1, first.Load())
	require.EqualValues(t, 2, second.Load())
	session := newSearchSession(f.key.ID, f.group.ID, "session-b")
	require.Equal(t, channel.Keys[1].ID, session.preferred().ChannelKeyID)
	require.Nil(t, newSearchSession(f.key.ID+1, f.group.ID, "session-b").preferred())
	require.Nil(t, newSearchSession(f.key.ID, f.group.ID+1, "session-b").preferred())
	require.Nil(t, newSearchSession(f.key.ID, f.group.ID, "different").preferred())
	require.Equal(t, channel.Keys[0].ID, balancer.GetSticky(f.key.ID, "alias", time.Hour).ChannelKeyID)
	tripped, _ := balancer.IsTripped(channel.ID, channel.Keys[0].ID, channel.Model)
	require.False(t, tripped, "unsupported search must not break ordinary chat")
	stats := op.StatsAPIKeyGet(f.key.ID)
	require.EqualValues(t, 2, stats.RequestSuccess)
	require.InDelta(t, 0.02, stats.InputCost+stats.OutputCost, 1e-10)
}

func TestAlphaSearchFailureDoesNotBillOrCommitInvalidResult(t *testing.T) {
	f := newSearchFixture(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			io.WriteString(w, "<html>landing page</html>")
		case 2:
			io.WriteString(w, `{"output":[{"type":"message"}]}`)
		case 3:
			io.WriteString(w, `{"error":{"message":"rate limit exceeded"}}`)
		case 4:
			http.Error(w, "sensitive error text", 404)
		case 5:
			w.Header().Set("Retry-After", "9")
			http.Error(w, "busy", 429)
		}
	}))
	defer server.Close()
	addKeyFailoverChannel(t, f.group, server.URL, 1, "source")
	for _, code := range []int{502, 502, 429, 404, 429} {
		rec := f.send(`{"model":"alias","id":"s","commands":{"open":[{"ref_id":"turn0search0"}]}}`)
		require.Equal(t, code, rec.Code, rec.Body.String())
		require.NotContains(t, rec.Body.String(), "sensitive error text")
		if code == 404 {
			require.Contains(t, rec.Body.String(), "alpha/search")
		}
		if calls.Load() == 5 {
			require.Equal(t, "9", rec.Header().Get("Retry-After"))
		}
	}
	stats := op.StatsAPIKeyGet(f.key.ID)
	require.Zero(t, stats.RequestSuccess)
	require.Zero(t, stats.InputCost+stats.OutputCost)
	require.Nil(t, newSearchSession(f.key.ID, f.group.ID, "s").preferred())
	logs, err := op.RelayLogList(t.Context(), nil, nil, nil, 1, 5)
	require.NoError(t, err)
	require.Len(t, logs, 5)
	for _, entry := range logs {
		require.Equal(t, "web_search", entry.BillingModel)
		require.Equal(t, "per_call", entry.BillingTier)
		require.Zero(t, entry.Cost)
		require.NotContains(t, entry.Error, "sensitive error text")
		require.Empty(t, entry.RequestContent)
		require.Empty(t, entry.ResponseContent)
	}
}

func TestAlphaSearchCommandRejectionDoesNotBlockOtherSearches(t *testing.T) {
	f := newSearchFixture(t)
	require.NoError(t, op.SettingSetInt(model.SettingKeyCircuitBreakerThreshold, 1))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		if strings.Contains(string(payload), "literature_search_query") {
			http.Error(w, "literature search is unavailable", http.StatusForbidden)
			return
		}
		io.WriteString(w, `{"output":"search available"}`)
	}))
	defer server.Close()
	addKeyFailoverChannel(t, f.group, server.URL, 1, "source")
	denied := f.send(`{"model":"alias","commands":{"literature_search_query":[{"q":"test"}]}}`)
	require.Equal(t, http.StatusForbidden, denied.Code)
	normal := f.send(`{"model":"alias","commands":{"search_query":[{"q":"test"}]}}`)
	require.Equal(t, http.StatusOK, normal.Code, normal.Body.String())
	require.InDelta(t, 0.01, op.StatsAPIKeyGet(f.key.ID).OutputCost, 1e-10)
}

func TestAlphaSearchStopsAtAPIKeyBudget(t *testing.T) {
	f := newSearchFixture(t)
	f.key.MaxCost = 0.01
	require.NoError(t, op.APIKeyUpdate(f.key, t.Context()))
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		io.WriteString(w, `{"output":"ok"}`)
	}))
	defer server.Close()
	addKeyFailoverChannel(t, f.group, server.URL, 1, "source")
	const body = `{"model":"alias","commands":{"search_query":[{"q":"test"}]}}`
	require.Equal(t, http.StatusOK, f.send(body).Code)
	rec := f.send(body)
	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "auth.api_key_cost_exceeded")
	require.EqualValues(t, 1, hits.Load())
}

func TestAlphaSearchDownstreamDisconnectIsTerminal(t *testing.T) {
	f := newSearchFixture(t)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.RequestURI() != "/custom/v1/alpha/search?version=test" {
			t.Errorf("unexpected upstream URL: %s", r.URL)
		}
		io.WriteString(w, `{"output":"partial test"}`)
	}))
	defer server.Close()
	channel := addKeyFailoverChannel(t, f.group, server.URL, 1, "a", "b")
	_, err := op.ChannelUpdate(&model.ChannelUpdateRequest{ID: channel.ID, BaseUrls: &[]model.BaseUrl{{URL: server.URL + "/custom/v1/?version=test"}}}, t.Context())
	require.NoError(t, err)
	writer := &brokenCompactWriter{httptest.NewRecorder(), "partial"}
	request := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"id":"closed","model":"alias","commands":{"search_query":[{"q":"test"}]}}`))
	request.Header.Set("Authorization", "Bearer "+f.key.APIKey)
	request.Header.Set("Content-Type", "application/json")
	f.engine.ServeHTTP(writer, request)
	require.EqualValues(t, 1, hits.Load())
	require.Nil(t, newSearchSession(f.key.ID, f.group.ID, "closed").preferred())
	stats := op.StatsAPIKeyGet(f.key.ID)
	require.Zero(t, stats.InputCost+stats.OutputCost)
	require.Zero(t, op.StatsChannelGet(channel.ID).RequestFailed)
	require.Zero(t, inFlightBodyBytes.Load())
	logs, err := op.RelayLogList(t.Context(), nil, nil, nil, 1, 1)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	require.Equal(t, channel.ID, logs[0].ChannelId)
	require.False(t, logs[0].Success)
}

func TestAlphaSearchConcurrentSessions(t *testing.T) {
	f := newSearchFixture(t)
	const requests = 24
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		io.WriteString(w, `{"output":"result","results":[]}`)
	}))
	defer server.Close()
	addKeyFailoverChannel(t, f.group, server.URL, 1, "source")
	var wg sync.WaitGroup
	for i := range requests {
		wg.Go(func() {
			body := fmt.Sprintf(`{"model":"alias","id":"session-%d","commands":{"open":[{"ref_id":"turn0search0"}]}}`, i%4)
			if rec := f.send(body); rec.Code != http.StatusOK {
				t.Errorf("unexpected %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, requests, hits.Load())
	for i := range 4 {
		require.NotNil(t, newSearchSession(f.key.ID, f.group.ID, fmt.Sprintf("session-%d", i)).preferred())
	}
	stats := op.StatsAPIKeyGet(f.key.ID)
	require.EqualValues(t, requests, stats.RequestSuccess)
	require.InDelta(t, 0.01*requests, stats.InputCost+stats.OutputCost, 1e-10)
	require.Zero(t, inFlightBodyBytes.Load())
}

func TestAlphaSearchSessionBoundAndExpiry(t *testing.T) {
	f := newSearchFixture(t)
	session := func(i int) searchSession {
		return newSearchSession(f.key.ID, f.group.ID, fmt.Sprintf("bounded-%d", i))
	}
	for i := range maxSearchSessions {
		session(i).remember(1, i+1)
	}
	session(0).remember(2, 3)
	session(maxSearchSessions).remember(3, 4)
	require.Equal(t, 2, session(0).preferred().ChannelID)
	require.Nil(t, session(1).preferred())
	require.Len(t, searchSessions.entries, maxSearchSessions)
	require.Equal(t, maxSearchSessions, searchSessions.order.Len())
	elem := searchSessions.entries[session(0)]
	old := elem.Value.(searchPreference)
	old.route.Timestamp = time.Now().Add(-2 * searchSessionTTL)
	elem.Value = old
	require.Nil(t, session(0).preferred())
	require.Len(t, searchSessions.entries, maxSearchSessions-1)
	require.Equal(t, maxSearchSessions-1, searchSessions.order.Len())
}

func TestAlphaSearchResponseValidation(t *testing.T) {
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{"output":"no results"}`, 200},
		{`{"output":"","results":null,"encrypted_output":null}`, 200},
		{`{"output":"error","results":[{"type":"error","message":"source unavailable"}]}`, 200},
		{`{"output":"not usable","status":"failed"}`, 502},
		{`{"output":"not usable","success":false}`, 502},
		{`{"output":"not usable","error":{"code":429}}`, 429},
		{`{"output":"not usable","results":{}}`, 502},
		{`{"output":null}`, 502},
		{`{"results":[]}`, 502},
		{`{"output":"truncated`, 502},
	} {
		_, status, err := validateAlphaSearch([]byte(tc.body))
		require.Equal(t, tc.status, status, tc.body)
		require.Equal(t, tc.status != 200, err != nil, tc.body)
	}
	_, err := readAlphaSearchBody(&http.Response{ContentLength: maxSearchResponseBytes + 1, Body: http.NoBody})
	require.Error(t, err)
}
