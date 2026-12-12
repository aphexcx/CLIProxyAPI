package test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	claudehandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
)

// These tests run one hub, its Claude executor and its Messages handler over
// loopback against stand-in upstreams: the central-hub cases of the hub's own
// timeouts, its outside groups, its client-key caps and allowed groups.

const t2Model = "claude-t2-model"

const t2AnswerSSE = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_t2","type":"message","role":"assistant","content":[],"model":"claude-t2-model","stop_reason":null,"usage":{"input_tokens":5,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}` + "\n\n" +
	"event: content_block_start\n" +
	`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello from upstream"}}` + "\n\n" +
	"event: content_block_stop\n" +
	`data: {"type":"content_block_stop","index":0}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}` + "\n\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

// Stand-in upstream modes.
const (
	modeAnswer int32 = iota
	modeHang
	modeStall
)

type standInUpstream struct {
	server *httptest.Server
	mode   atomic.Int32
	calls  atomic.Int32
	done   chan struct{}
}

func newStandInUpstream(t *testing.T, mode int32) *standInUpstream {
	t.Helper()
	u := &standInUpstream{done: make(chan struct{})}
	u.mode.Store(mode)
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		switch u.mode.Load() {
		case modeHang:
			select {
			case <-r.Context().Done():
			case <-u.done:
			}
		case modeStall:
			w.Header().Set("Content-Type", "text/event-stream")
			head := t2AnswerSSE[:strings.Index(t2AnswerSSE, "event: content_block_stop")]
			_, _ = io.WriteString(w, head)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-u.done:
			}
		default:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, t2AnswerSSE)
		}
	}))
	t.Cleanup(func() {
		close(u.done)
		u.server.Close()
	})
	return u
}

type t2Credential struct {
	id      string
	baseURL string
	attrs   map[string]string
	// models the credential serves; t2Model when empty.
	models []*registry.ModelInfo
}

type t2Hub struct {
	manager *coreauth.Manager
	router  *gin.Engine
	logsDir string
}

func newT2Hub(t *testing.T, cfg *config.Config, sdk sdkconfig.SDKConfig, creds ...t2Credential) *t2Hub {
	t.Helper()
	gin.SetMode(gin.TestMode)
	if cfg == nil {
		cfg = &config.Config{}
	}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(runtimeexecutor.NewClaudeExecutor(cfg))
	for _, cred := range creds {
		attrs := map[string]string{"api_key": "upstream-test-key", "base_url": cred.baseURL}
		for key, value := range cred.attrs {
			attrs[key] = value
		}
		auth := &coreauth.Auth{ID: cred.id, Provider: "claude", Status: coreauth.StatusActive, Attributes: attrs}
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("Register(%s): %v", cred.id, errRegister)
		}
		models := cred.models
		if len(models) == 0 {
			models = []*registry.ModelInfo{{ID: t2Model}}
		}
		registry.GetGlobalRegistry().RegisterClient(cred.id, "claude", models)
		id := cred.id
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	hub := &t2Hub{manager: manager, router: gin.New(), logsDir: t.TempDir()}
	requestLogger := logging.NewFileRequestLogger(false, hub.logsDir, "", 10)
	requestLogger.SetErrorLogsDisabled(cfg.DisableErrorLogs)
	hub.router.Use(middleware.RequestLoggingMiddleware(requestLogger))
	hub.router.Use(func(c *gin.Context) {
		if key := c.GetHeader("X-Test-Client-Key"); key != "" {
			c.Set("userApiKey", key)
		}
		c.Next()
	})
	handler := claudehandlers.NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdk, manager))
	hub.router.POST("/v1/messages", handler.ClaudeMessages)
	return hub
}

type t2Reply struct {
	status  int
	body    string
	headers http.Header
	took    time.Duration
}

func (h *t2Hub) send(t *testing.T, clientKey, session string, stream bool) t2Reply {
	t.Helper()
	return h.sendModel(t, clientKey, session, t2Model, stream)
}

func (h *t2Hub) sendModel(t *testing.T, clientKey, session, model string, stream bool) t2Reply {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"max_tokens":16,"stream":%t,"messages":[{"role":"user","content":"hi from %s"}]}`, model, stream, session)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Claude-Code-Session-Id", session)
	if clientKey != "" {
		req.Header.Set("X-Test-Client-Key", clientKey)
	}
	rec := httptest.NewRecorder()
	start := time.Now()
	h.router.ServeHTTP(rec, req)
	return t2Reply{status: rec.Code, body: rec.Body.String(), headers: rec.Header(), took: time.Since(start)}
}

func TestHubFailsOverFromAHungUpstreamWithinTheFirstByteTimeout(t *testing.T) {
	hung := newStandInUpstream(t, modeHang)
	answering := newStandInUpstream(t, modeAnswer)
	hub := newT2Hub(t, nil, sdkconfig.SDKConfig{},
		t2Credential{id: "t2-hung", baseURL: hung.server.URL, attrs: map[string]string{"priority": "10", coreauth.FirstByteTimeoutAttribute: "1"}},
		t2Credential{id: "t2-answering", baseURL: answering.server.URL, attrs: map[string]string{"priority": "0"}})
	reply := hub.send(t, "", "session-hung-1", true)
	if reply.status != http.StatusOK || !strings.Contains(reply.body, "hello from upstream") {
		t.Fatalf("status %d body %q, want the answering upstream's reply", reply.status, reply.body)
	}
	if reply.took < time.Second || reply.took > 4*time.Second {
		t.Fatalf("the turn took %s, want it to fail over just after the 1s first-byte timeout", reply.took)
	}
	next := hub.send(t, "", "session-hung-2", true)
	if next.status != http.StatusOK || hung.calls.Load() != 1 {
		t.Fatalf("next pick: status %d, hung upstream called %d times; want the hung credential left alone while it cools", next.status, hung.calls.Load())
	}
	if next.took > time.Second {
		t.Fatalf("the next turn took %s; it waited on the hung credential again", next.took)
	}
}

func TestHubEndsAStalledStreamWithinTheSilenceTimeoutAndMovesTheNextPickOff(t *testing.T) {
	stalled := newStandInUpstream(t, modeStall)
	answering := newStandInUpstream(t, modeAnswer)
	hub := newT2Hub(t, nil, sdkconfig.SDKConfig{},
		t2Credential{id: "t2-stalled", baseURL: stalled.server.URL, attrs: map[string]string{"priority": "10",
			coreauth.FirstByteTimeoutAttribute: "5", coreauth.SilenceTimeoutAttribute: "1"}},
		t2Credential{id: "t2-answering-2", baseURL: answering.server.URL, attrs: map[string]string{"priority": "0"}})
	reply := hub.send(t, "", "session-stall-1", true)
	if reply.took < time.Second || reply.took > 4*time.Second {
		t.Fatalf("the stalled turn took %s, want it ended just after the 1s silence timeout", reply.took)
	}
	if !strings.Contains(reply.body, "hello from upstream") || !strings.Contains(reply.body, "upstream went silent for 1s") {
		t.Fatalf("stalled turn body = %q, want the partial answer then the silence error", reply.body)
	}
	if strings.Contains(reply.body, stalled.server.URL) || strings.Contains(reply.body, strings.TrimPrefix(stalled.server.URL, "http://")) {
		t.Fatalf("the error names the upstream's address: %q", reply.body)
	}
	next := hub.send(t, "", "session-stall-2", true)
	if next.status != http.StatusOK || stalled.calls.Load() != 1 {
		t.Fatalf("next pick: status %d, stalled upstream called %d times; want it left alone while it cools", next.status, stalled.calls.Load())
	}
}

func TestSeatlessHubEndsAHungTurnWithAPlainErrorAndServesWhenTheUpstreamAnswersAgain(t *testing.T) {
	// The one credential is the overflow group; nothing can fall back. Its
	// cooldown is turned off here so the next turn reaches the upstream at once.
	coreauth.SetTransientErrorCooldownSeconds(-1)
	t.Cleanup(func() { coreauth.SetTransientErrorCooldownSeconds(0) })
	central := newStandInUpstream(t, modeHang)
	hub := newT2Hub(t, nil, sdkconfig.SDKConfig{},
		t2Credential{id: "t2-central-only", baseURL: central.server.URL, attrs: map[string]string{
			coreauth.OverflowAttribute: "true", coreauth.FirstByteTimeoutAttribute: "1", coreauth.SilenceTimeoutAttribute: "1"}})
	for _, stream := range []bool{true, false} {
		central.mode.Store(modeHang)
		reply := hub.send(t, "", fmt.Sprintf("seatless-%t", stream), stream)
		if reply.status != http.StatusGatewayTimeout {
			t.Fatalf("stream=%t: hung turn status %d body %q, want 504", stream, reply.status, reply.body)
		}
		if reply.took < time.Second || reply.took > 4*time.Second {
			t.Fatalf("stream=%t: the hung turn took %s, want it ended just after 1s", stream, reply.took)
		}
		if !strings.Contains(reply.body, "upstream sent no first byte within 1s") {
			t.Fatalf("stream=%t: body %q, want the plain timeout", stream, reply.body)
		}
		if strings.Contains(reply.body, strings.TrimPrefix(central.server.URL, "http://")) {
			t.Fatalf("stream=%t: the error names the upstream's address: %q", stream, reply.body)
		}
		central.mode.Store(modeAnswer)
		again := hub.send(t, "", fmt.Sprintf("seatless-%t", stream), stream)
		if again.status != http.StatusOK || !strings.Contains(again.body, "hello from upstream") {
			t.Fatalf("stream=%t: once the upstream answers, status %d body %q, want it served", stream, again.status, again.body)
		}
	}
}

func closedLoopbackURL(t *testing.T, marker string) string {
	t.Helper()
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	addr := listener.Addr().String()
	if errClose := listener.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	return "http://" + addr + "/" + marker
}

func captureHubLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	logger := log.StandardLogger()
	previousOut, previousLevel := logger.Out, logger.GetLevel()
	logger.SetOutput(&buf)
	logger.SetLevel(log.DebugLevel)
	t.Cleanup(func() {
		logger.SetOutput(previousOut)
		logger.SetLevel(previousLevel)
	})
	return &buf
}

func filesHolding(t *testing.T, dir, marker string) []string {
	t.Helper()
	var holding []string
	errWalk := filepath.Walk(dir, func(path string, info os.FileInfo, errInfo error) error {
		if errInfo != nil || info.IsDir() {
			return errInfo
		}
		data, errRead := os.ReadFile(path)
		if errRead != nil {
			return errRead
		}
		if bytes.Contains(data, []byte(marker)) {
			holding = append(holding, path)
		}
		return nil
	})
	if errWalk != nil {
		t.Fatal(errWalk)
	}
	return holding
}

func TestOutsideGroupFailureReachesNoCallerBodyHeaderOrLogWithItsAddress(t *testing.T) {
	marker := fmt.Sprintf("outside-marker-%d", time.Now().UnixNano())
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream-Host", marker+".example")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"balancer `+marker+` refused"}}`)
	}))
	t.Cleanup(refusing.Close)
	for name, baseURL := range map[string]string{
		"transport failure": closedLoopbackURL(t, marker),
		"upstream 500":      refusing.URL + "/" + marker,
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureHubLogs(t)
			cfg := &config.Config{DisableErrorLogs: true}
			hub := newT2Hub(t, cfg, sdkconfig.SDKConfig{PassthroughHeaders: true},
				t2Credential{id: "t2-outside-" + strings.ReplaceAll(name, " ", "-"), baseURL: baseURL,
					attrs: map[string]string{coreauth.OutsideAttribute: "true", coreauth.CredentialGroupAttribute: "outside-a"}})
			for _, stream := range []bool{true, false} {
				reply := hub.send(t, "box-key", fmt.Sprintf("outside-%t", stream), stream)
				if reply.status < 400 {
					t.Fatalf("stream=%t: status %d, want the failure answered", stream, reply.status)
				}
				if !strings.Contains(reply.body, "upstream request failed (status ") {
					t.Fatalf("stream=%t: body %q, want the fixed body", stream, reply.body)
				}
				if strings.Contains(reply.body, marker) {
					t.Fatalf("stream=%t: body names the outside upstream: %q", stream, reply.body)
				}
				for key, values := range reply.headers {
					if strings.Contains(key+strings.Join(values, ","), marker) {
						t.Fatalf("stream=%t: header %s names the outside upstream", stream, key)
					}
				}
			}
			if strings.Contains(logs.String(), marker) {
				t.Fatalf("the hub's log names the outside upstream:\n%s", logs.String())
			}
			if files := filesHolding(t, hub.logsDir, marker); len(files) > 0 {
				t.Fatalf("log files name the outside upstream: %v", files)
			}
		})
	}
}

// waitForMeteredCalls waits until the hub's meter has counted calls requests of a key.
func waitForMeteredCalls(t *testing.T, manager *coreauth.Manager, label string, calls int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var counted int64
		for _, row := range manager.ClientKeyUsageReport(time.Now()).Rows {
			if row.Label == label {
				counted += row.Requests
			}
		}
		if counted >= calls {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the meter did not count %d calls for %s in time", calls, label)
}

// noMeter takes the meter's place once a test ends.
type noMeter struct{}

func (noMeter) HandleUsage(context.Context, usage.Record) {}

func meterThisHub(t *testing.T, manager *coreauth.Manager) {
	t.Helper()
	usage.RegisterNamedPlugin("client-key-meter", manager.ClientKeyMeterPlugin())
	t.Cleanup(func() { usage.RegisterNamedPlugin("client-key-meter", noMeter{}) })
}

func TestTinyCapReachedInAFewCallsAnswers429WithItsBody(t *testing.T) {
	outside := newStandInUpstream(t, modeAnswer)
	seats := newStandInUpstream(t, modeAnswer)
	cfg := &config.Config{}
	cfg.APIKeyPolicies = map[string]config.APIKeyPolicy{
		"box-capped-only": {Label: "box-capped-only", AllowedGroups: []string{"outside-a"},
			MonthlyCaps: map[string]config.MonthlyCap{"outside-a": {Tokens: 25}}},
		"box-with-seats": {Label: "box-with-seats",
			MonthlyCaps: map[string]config.MonthlyCap{"outside-a": {Tokens: 25}}},
	}
	hub := newT2Hub(t, cfg, sdkconfig.SDKConfig{},
		t2Credential{id: "t2-cap-outside", baseURL: outside.server.URL, attrs: map[string]string{"priority": "10", coreauth.CredentialGroupAttribute: "outside-a"}},
		t2Credential{id: "t2-cap-seats", baseURL: seats.server.URL, attrs: map[string]string{"priority": "0", coreauth.CredentialGroupAttribute: "hub-seats"}})
	meterThisHub(t, hub.manager)
	for _, key := range []string{"box-capped-only", "box-with-seats"} {
		// Each answer counts 5 input and 5 output tokens: three calls pass 25.
		for call := 1; call <= 3; call++ {
			reply := hub.send(t, key, fmt.Sprintf("%s-%d", key, call), true)
			if reply.status != http.StatusOK {
				t.Fatalf("%s call %d: status %d body %q, want it served under the cap", key, call, reply.status, reply.body)
			}
			waitForMeteredCalls(t, hub.manager, key, int64(call))
		}
	}
	capped := hub.send(t, "box-capped-only", "box-capped-only-4", true)
	if capped.status != http.StatusTooManyRequests || !strings.Contains(capped.body, "monthly cap reached; resets at ") {
		t.Fatalf("past the cap: status %d body %q, want 429 monthly cap reached", capped.status, capped.body)
	}
	if capped.headers.Get("Retry-After") == "" {
		t.Fatal("the cap answer carries no Retry-After until the month turns")
	}
	outsideCalls := outside.calls.Load()
	served := hub.send(t, "box-with-seats", "box-with-seats-4", true)
	if served.status != http.StatusOK || outside.calls.Load() != outsideCalls || seats.calls.Load() != 1 {
		t.Fatalf("a key capped on one group: status %d, outside calls %d -> %d, seat calls %d; want it served by the uncapped group",
			served.status, outsideCalls, outside.calls.Load(), seats.calls.Load())
	}
}

func TestClientKeyNotAllowedAGroupNeverReachesIt(t *testing.T) {
	outside := newStandInUpstream(t, modeAnswer)
	seats := newStandInUpstream(t, modeAnswer)
	cfg := &config.Config{}
	cfg.APIKeyPolicies = map[string]config.APIKeyPolicy{"box-seats-only": {Label: "box-seats-only", AllowedGroups: []string{"hub-seats"}}}
	hub := newT2Hub(t, cfg, sdkconfig.SDKConfig{},
		t2Credential{id: "t2-allow-outside", baseURL: outside.server.URL, attrs: map[string]string{"priority": "10", coreauth.CredentialGroupAttribute: "outside-a"}},
		t2Credential{id: "t2-allow-seats", baseURL: seats.server.URL, attrs: map[string]string{"priority": "0", coreauth.CredentialGroupAttribute: "hub-seats"}})
	for i := 0; i < 4; i++ {
		if reply := hub.send(t, "box-seats-only", fmt.Sprintf("allow-%d", i), true); reply.status != http.StatusOK {
			t.Fatalf("call %d: status %d body %q", i, reply.status, reply.body)
		}
	}
	if outside.calls.Load() != 0 {
		t.Fatalf("a key not allowed the outside group reached it %d times", outside.calls.Load())
	}
	if reply := hub.send(t, "key-without-policy", "allow-open", true); reply.status != http.StatusOK || outside.calls.Load() != 1 {
		t.Fatalf("a key without a policy: status %d, outside calls %d; want today's behavior (every group)", reply.status, outside.calls.Load())
	}
}

// An outside group's SSE error event, mid-stream or as its first event, and
// its response headers reach no caller: the caller reads the fixed error.
func TestOutsideGroupStreamErrorEventAndHeadersReachNoCaller(t *testing.T) {
	marker := fmt.Sprintf("outside-sse-marker-%d", time.Now().UnixNano())
	errorEvent := "event: error\n" +
		`data: {"type":"error","error":{"type":"overloaded_error","message":"balancer ` + marker + ` overloaded"}}` + "\n\n"
	messageStart := t2AnswerSSE[:strings.Index(t2AnswerSSE, "event: content_block_start")]
	cases := []struct {
		name string
		body string
	}{
		{name: "error event after message_start", body: messageStart + errorEvent},
		{name: "error event as the first event", body: errorEvent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("X-Upstream-Host", marker+".example")
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(upstream.Close)
			hub := newT2Hub(t, &config.Config{DisableErrorLogs: true}, sdkconfig.SDKConfig{PassthroughHeaders: true},
				t2Credential{id: "t2-outside-sse-" + strings.ReplaceAll(tc.name, " ", "-"), baseURL: upstream.URL,
					attrs: map[string]string{coreauth.OutsideAttribute: "true", coreauth.CredentialGroupAttribute: "outside-a"}})
			reply := hub.send(t, "box-key", "outside-sse-error", true)
			if strings.Contains(reply.body, marker) {
				t.Fatalf("status %d: the caller's body names the outside upstream:\n%s", reply.status, reply.body)
			}
			for key, values := range reply.headers {
				if strings.Contains(key+strings.Join(values, ","), marker) {
					t.Fatalf("header %s names the outside upstream", key)
				}
			}
			if !strings.Contains(reply.body, "upstream request failed (status ") {
				t.Fatalf("status %d body %q, want the fixed error", reply.status, reply.body)
			}
		})
	}
}

// A per-model token cap counts the model the request was admitted for, so
// `auto` and the CLI's [1m] spelling cannot slip past it.
func TestPerModelTokenCapStopsAutoAndTheOneMillionSpelling(t *testing.T) {
	cases := []struct {
		name      string
		served    *registry.ModelInfo
		requested string
	}{
		// The newest registered model is what `auto` resolves to.
		{name: "auto", served: &registry.ModelInfo{ID: "claude-t2-auto-model", Created: 1 << 42}, requested: "auto"},
		{name: "one-million spelling", served: &registry.ModelInfo{ID: "claude-opus-4-6"}, requested: "claude-opus-4-6[1m]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newStandInUpstream(t, modeAnswer)
			key := "box-model-cap-" + strings.ReplaceAll(tc.name, " ", "-")
			cfg := &config.Config{}
			// Each answer counts 5 input and 5 output tokens: one call reaches 10.
			cfg.APIKeyPolicies = map[string]config.APIKeyPolicy{key: {Label: key,
				MonthlyCaps: map[string]config.MonthlyCap{"central": {Tokens: 10}}}}
			hub := newT2Hub(t, cfg, sdkconfig.SDKConfig{},
				t2Credential{id: "t2-model-cap-" + strings.ReplaceAll(tc.name, " ", "-"), baseURL: upstream.server.URL,
					attrs: map[string]string{coreauth.CredentialGroupAttribute: "central"}, models: []*registry.ModelInfo{tc.served}})
			meterThisHub(t, hub.manager)
			first := hub.sendModel(t, key, key+"-1", tc.requested, true)
			if first.status != http.StatusOK {
				t.Fatalf("first call: status %d body %q, want it served under the cap", first.status, first.body)
			}
			waitForMeteredCalls(t, hub.manager, key, 1)
			second := hub.sendModel(t, key, key+"-2", tc.requested, true)
			if second.status != http.StatusTooManyRequests || !strings.Contains(second.body, "monthly cap reached") {
				t.Fatalf("past the cap: status %d body %q, upstream calls %d; want 429 monthly cap reached", second.status, second.body, upstream.calls.Load())
			}
			if upstream.calls.Load() != 1 {
				t.Fatalf("the upstream was called %d times, want once", upstream.calls.Load())
			}
		})
	}
}

// An outside group's response headers reach no caller on a served turn
// either, streamed or not, even with header passthrough on.
func TestOutsideGroupResponseHeadersReachNoCaller(t *testing.T) {
	marker := fmt.Sprintf("outside-header-marker-%d", time.Now().UnixNano())
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Upstream-Host", marker+".example")
		_, _ = io.WriteString(w, t2AnswerSSE)
	}))
	t.Cleanup(upstream.Close)
	hub := newT2Hub(t, nil, sdkconfig.SDKConfig{PassthroughHeaders: true},
		t2Credential{id: "t2-outside-headers", baseURL: upstream.URL,
			attrs: map[string]string{coreauth.OutsideAttribute: "true", coreauth.CredentialGroupAttribute: "outside-a"}})
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			reply := hub.send(t, "box-key", fmt.Sprintf("outside-headers-%t", stream), stream)
			if reply.status != http.StatusOK || !strings.Contains(reply.body, "hello from upstream") {
				t.Fatalf("status %d body %q, want the turn served", reply.status, reply.body)
			}
			for key, values := range reply.headers {
				if strings.Contains(key+strings.Join(values, ","), marker) {
					t.Fatalf("header %s names the outside upstream", key)
				}
			}
		})
	}
}
