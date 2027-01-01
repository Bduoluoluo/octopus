package relay

import (
	"bufio"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
	"github.com/xuanli27/octopus/internal/transformer/inbound"
	ir "github.com/xuanli27/octopus/internal/transformer/model"
	"github.com/xuanli27/octopus/internal/transformer/outbound"
)

// The provider cannot send the next event until a real downstream HTTP
// client receives the previous one. A recorder alone cannot detect buffering.
func TestRelayDeliversTextBeforeCompletion(t *testing.T) {
	for _, forcedGzip := range []bool{false, true} {
		t.Run(map[bool]string{false: "negotiated", true: "forced gzip"}[forcedGzip], func(t *testing.T) {
			testIncrementalDelivery(t, forcedGzip)
		})
	}
}

func testIncrementalDelivery(t *testing.T, forcedGzip bool) {
	ctx := setupRelayTestDB(t)
	// The pre-stream writer must relinquish ownership without canceling
	// the HTTP request that's now delivering content.
	setHeartbeatSettings(t, "15", "5")
	group := &model.Group{Name: "stream-progress", Mode: model.GroupModeFailover}
	require.NoError(t, op.GroupCreate(group, ctx))
	received := make(chan struct{})
	end := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "text/event-stream" || r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("unexpected SSE negotiation: %q / %q", r.Header.Get("Accept"), r.Header.Get("Accept-Encoding"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		var dst io.Writer = w
		var compressed *gzip.Writer
		if forcedGzip || strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			// Some proxies flush the HTTP writer but not their gzip buffer.
			w.Header().Set("Content-Encoding", "gzip")
			compressed = gzip.NewWriter(w)
			defer compressed.Close()
			dst = compressed
		}
		io.WriteString(dst, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-4o-mini\"}}\n\n")
		for _, word := range []string{"first", "second"} {
			io.WriteString(dst, "data: {\"type\":\"response.output_text.delta\",\"delta\":\""+word+"\"}\n\n")
			if forcedGzip {
				compressed.Flush()
			}
			w.(http.Flusher).Flush()
			select {
			case <-received:
			case <-r.Context().Done():
				return
			case <-end:
				return
			}
		}
		io.WriteString(dst, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":2}}}\n\n")
	}))
	defer upstream.Close()
	addKeyFailoverChannel(t, group, upstream.URL, 1, "test")
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := gin.CreateTestContext(w)
		c.Request = r
		c.Set("api_key_id", 22)
		Handler(inbound.InboundTypeOpenAIResponse, c)
	}))
	defer gateway.Close()
	defer close(end)
	client := gateway.Client()
	client.Timeout = 3 * time.Second
	res, err := client.Post(gateway.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"stream-progress","input":"hi","stream":true}`))
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, "no", res.Header.Get("X-Accel-Buffering"))
	scanner := bufio.NewScanner(res.Body)
	var words []string
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), `"type":"response.output_text.delta"`) {
			words = append(words, scanner.Text())
			select {
			case received <- struct{}{}:
			case <-time.After(2 * time.Second):
				t.Fatal("upstream did not wait for incremental delivery")
			}
		}
	}
	require.NoError(t, scanner.Err())
	require.Len(t, words, 2)
	require.Contains(t, words[0], "first")
	require.Contains(t, words[1], "second")
	require.Contains(t, res.Header.Get("Cache-Control"), "no-transform")
	require.EqualValues(t, 2, op.StatsAPIKeyGet(22).OutputToken)
}

func TestRelayDownstreamWriteFailureStopsRetries(t *testing.T) {
	for _, mode := range []string{"zero", "partial", "flush"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			channel := setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"hello"}`+"\n\n"+terminalEvent)
			})
			group, err := op.GroupGetEnabledMap("compact-v2", t.Context())
			require.NoError(t, err)
			addKeyFailoverChannel(t, &group, strings.TrimSuffix(channel.GetBaseUrl(), "/v1"), 2, "backup")
			w := &brokenCompactWriter{httptest.NewRecorder(), mode}
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"compact-v2","stream":true,"input":"hi"}`))
			Handler(inbound.InboundTypeOpenAIResponse, c)
			require.EqualValues(t, 1, calls.Load())
			require.Zero(t, op.StatsChannelGet(channel.ID).RequestFailed)
			require.Zero(t, op.StatsChannelGet(channel.ID).RequestSuccess)
			require.NotContains(t, w.Body.String(), "response.completed")
		})
	}
}

func TestRelayHeartbeatFailureInterruptsHeaderWait(t *testing.T) {
	var calls atomic.Int32
	channel := setupCompactV2(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
			t.Error("upstream was not canceled after failed heartbeat")
		}
	})
	setHeartbeatSettings(t, "15", "1")
	w := &brokenCompactWriter{httptest.NewRecorder(), "flush"}
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"compact-v2","stream":true,"input":"hi"}`))
	Handler(inbound.InboundTypeOpenAIResponse, c)
	require.EqualValues(t, 1, calls.Load())
	require.Zero(t, op.StatsChannelGet(channel.ID).RequestFailed)
	require.Equal(t, ":\n\n", w.Body.String())
}

func TestWSStreamStopsAtStringStatusWithoutClosingConnection(t *testing.T) {
	client, server := newTestWSConnPair(t)
	defer client.CloseNow()
	defer server.CloseNow()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	reader := &wsUpstreamReader{conn: client}
	first := `{"type":"response.done","status":"completed","error":{},"response":{"id":"r1","status":"completed"}}`
	next := `{"type":"response.created","response":{"id":"r2"}}`
	for _, frame := range []string{first, next} {
		require.NoError(t, server.Write(ctx, websocket.MessageText, []byte(frame)))
	}
	data, err := reader.ReadEvent(ctx)
	require.NoError(t, err)
	require.Equal(t, first, string(data))
	_, err = reader.ReadEvent(ctx)
	require.ErrorIs(t, err, io.EOF)
	_, data, err = client.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, next, string(data))

	reader = &wsUpstreamReader{conn: client}
	require.NoError(t, server.Write(ctx, websocket.MessageText, []byte(`{"type":"error","status":429,"error":{"code":429,"message":"busy"}}`)))
	_, err = reader.ReadEvent(ctx)
	var upstreamErr *wsUpstreamEventError
	require.ErrorAs(t, err, &upstreamErr)
	require.Equal(t, "429", upstreamErr.Code)
	require.Equal(t, http.StatusTooManyRequests, reader.FailureStatus())
}

func TestRelayPassthroughUsesPayloadTypeBeforeSSEEventName(t *testing.T) {
	writer := &notifyStreamWriter{header: http.Header{}}
	ra, _ := newOpenAIResponsesPassthroughAttempt(writer)
	cfg := ra.outAdapter.(ir.PassthroughCapable).PassthroughConfig()
	body := "event: response.completed\n" +
		`data: {"type":"response.output_text.delta","delta":"one"}` + "\n\n" +
		`data: {"type":"response.output_text.delta","delta":"two"}` + "\n\n" +
		`data: {"type":"response.completed","response":{"id":"resp","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":2}}}` + "\n\n"
	require.NoError(t, ra.handleStreamResponsePassthroughV2(t.Context(), sseTestResponse(body), cfg))
	require.Equal(t, body, writer.buf.String())
	ra.collectResponse()
	require.EqualValues(t, 2, ra.metrics.Stats.OutputToken)
}

func TestRelayStreamRequestHeaders(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		stream, custom           bool
		wantAccept, wantEncoding string
	}{
		{"stream", true, false, "text/event-stream", "identity"},
		{"custom", true, true, "application/x-events", "gzip"},
		{"json", false, false, "application/json", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ra, _ := newOpenAIResponsesPassthroughAttempt(nil)
			ra.internalRequest.Stream = &tc.stream
			ra.c.Request.Header.Set("Accept", "application/json")
			ra.c.Request.Header.Set("Accept-Encoding", "br, gzip")
			if tc.custom {
				ra.channel.CustomHeader = []model.CustomHeader{
					{HeaderKey: "accept", HeaderValue: tc.wantAccept},
					{HeaderKey: "accept-encoding", HeaderValue: tc.wantEncoding},
				}
			}
			req := httptest.NewRequest(http.MethodPost, "/responses", nil)
			ra.copyHeaders(req)
			require.Equal(t, tc.wantAccept, req.Header.Get("Accept"))
			require.Equal(t, tc.wantEncoding, req.Header.Get("Accept-Encoding"))
		})
	}
}

// An upstream withholds its terminal event until the first text reaches
// the client, then keeps the transport open. Neither boundary may block.
func TestRelayDeliversTextBeforeTerminalAndFinishesBeforeEOF(t *testing.T) {
	clients := []struct {
		name     string
		inbound  inbound.InboundType
		format   ir.APIFormat
		terminal string
	}{
		{"chat", inbound.InboundTypeOpenAIChat, ir.APIFormatOpenAIChatCompletion, "data: [DONE]"},
		{"responses", inbound.InboundTypeOpenAIResponse, ir.APIFormatOpenAIResponse, `"type":"response.completed"`},
		{"messages", inbound.InboundTypeAnthropic, ir.APIFormatAnthropicMessage, `"type":"message_stop"`},
	}
	for _, tc := range []struct {
		name        string
		channel     outbound.OutboundType
		first, last string
	}{
		{"responses", outbound.OutboundTypeOpenAIResponse,
			`data: {"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"output_text","text":"first-word"}}` + "\n\n",
			`data: {"type":"response.completed","response":{"id":"resp_2","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":2}}}` + "\n\n"},
		{"messages", outbound.OutboundTypeAnthropic,
			`data: {"type":"message_start","message":{"id":"msg","model":"claude","role":"assistant","content":[],"usage":{"input_tokens":3}}}` + "\n\n" +
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"first-word"}}` + "\n\n",
			`data: {"type":"content_block_stop","index":0}` + "\n\n" +
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}` + "\n\n" +
				`data: {"type":"message_stop"}` + "\n\n"},
		{"chat", outbound.OutboundTypeOpenAIChat,
			`data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"first-word"},"finish_reason":"stop"}]}` + "\n\n",
			`data: {"object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}` + "\n\ndata: [DONE]\n\n"},
	} {
		for _, client := range clients {
			t.Run(tc.name+"-to-"+client.name, func(t *testing.T) {
				ra, _ := newEmptyStreamTestAttempt(t, client.inbound, client.format, tc.channel)
				received := make(chan struct{})
				downstream := &notifyStreamWriter{header: http.Header{}}
				downstream.onWrite = func(p []byte) {
					if strings.Contains(string(p), "first-word") {
						downstream.onWrite = nil
						close(received)
					}
				}
				ra.streamWriter = downstream
				reader, writer := io.Pipe()
				defer writer.Close()
				response := sseTestResponse("")
				response.Body = reader
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				go func() {
					if _, err := io.WriteString(writer, tc.first); err != nil {
						return
					}
					select {
					case <-received:
						_, _ = io.WriteString(writer, tc.last)
					case <-ctx.Done():
					}
				}()
				var err error
				if adapter, ok := ra.outAdapter.(ir.PassthroughCapable); ok && adapter.CanPassthrough(client.format) {
					err = ra.handleStreamResponsePassthroughV2(ctx, response, adapter.PassthroughConfig())
				} else {
					err = ra.handleStreamResponseV2(ctx, response)
				}
				require.NoError(t, err, "relay blocked before first text or waited for transport EOF")
				require.Equal(t, 1, strings.Count(downstream.buf.String(), client.terminal))
				ra.collectResponse()
				require.EqualValues(t, 3, ra.metrics.Stats.InputToken)
				require.EqualValues(t, 2, ra.metrics.Stats.OutputToken)
			})
		}
	}
}
