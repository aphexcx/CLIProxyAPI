package handlers_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type opus56StubClaudeExecutor struct {
	mu           sync.Mutex
	seenModels   []string
	streamSeq    atomic.Int32
	executeCalls atomic.Int32
	countCalls   atomic.Int32
}

func (e *opus56StubClaudeExecutor) Identifier() string { return "claude" }

func (e *opus56StubClaudeExecutor) record(model string) {
	e.mu.Lock()
	e.seenModels = append(e.seenModels, model)
	e.mu.Unlock()
}

func (e *opus56StubClaudeExecutor) Execute(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.record(req.Model)
	n := e.executeCalls.Add(1)
	switch opts.SourceFormat.String() {
	case "claude":
		return coreexecutor.Response{
			Payload: []byte(fmt.Sprintf(`{"id":"msg_%d","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`, n, req.Model)),
		}, nil
	case "openai":
		return coreexecutor.Response{
			Payload: []byte(fmt.Sprintf(`{"id":"chatcmpl_%d","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, n, req.Model)),
		}, nil
	default:
		return coreexecutor.Response{
			Payload: []byte(fmt.Sprintf(`{"id":"resp_%d","object":"response","status":"completed","model":%q,"output":[]}`, n, req.Model)),
		}, nil
	}
}

func (e *opus56StubClaudeExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.record(req.Model)
	n := e.streamSeq.Add(1)
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{
		Payload: []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_ws_%d","model":%q,"status":"completed","output":[]}}`, n, req.Model)),
	}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *opus56StubClaudeExecutor) Refresh(_ context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
	return a, nil
}

func (e *opus56StubClaudeExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.record(req.Model)
	e.countCalls.Add(1)
	return coreexecutor.Response{Payload: []byte(`{"input_tokens":7}`)}, nil
}

func (e *opus56StubClaudeExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestClaudeOpus56CatalogMetadataAndModelsEndpoint(t *testing.T) {
	models := registry.GetClaudeModels()
	var opus56 *registry.ModelInfo
	for _, m := range models {
		if m == nil {
			continue
		}
		if m.ID == "claude-opus-5-6" {
			opus56 = m
		}
		if strings.HasPrefix(m.ID, "claude-opus-5-6") && strings.Contains(m.ID, "fast") {
			t.Fatalf("unexpected fast variant for Opus 5.6 in GetClaudeModels: %q", m.ID)
		}
	}
	if opus56 == nil {
		t.Fatal("claude-opus-5-6 missing from registry.GetClaudeModels()")
	}
	if opus56.Type != "claude" {
		t.Errorf("Type = %q, want claude", opus56.Type)
	}
	if opus56.OwnedBy != "anthropic" {
		t.Errorf("OwnedBy = %q, want anthropic", opus56.OwnedBy)
	}
	if opus56.DisplayName != "Claude Opus 5.6" {
		t.Errorf("DisplayName = %q, want Claude Opus 5.6", opus56.DisplayName)
	}
	if opus56.Created != 1797811200 {
		t.Errorf("Created = %d, want 1797811200", opus56.Created)
	}
	if opus56.ContextLength != 1000000 {
		t.Errorf("ContextLength = %d, want 1000000", opus56.ContextLength)
	}
	if opus56.MaxCompletionTokens != 128000 {
		t.Errorf("MaxCompletionTokens = %d, want 128000", opus56.MaxCompletionTokens)
	}
	if opus56.NativeCapabilities == nil || opus56.NativeCapabilities.WebSearch == nil || !*opus56.NativeCapabilities.WebSearch {
		t.Errorf("NativeCapabilities.WebSearch = %+v, want true", opus56.NativeCapabilities)
	}
	if opus56.Thinking == nil {
		t.Fatal("Thinking is nil")
	}
	if opus56.Thinking.ZeroAllowed {
		t.Errorf("Thinking.ZeroAllowed = true, want false")
	}
	if !opus56.Thinking.DynamicAllowed {
		t.Errorf("Thinking.DynamicAllowed = false, want true")
	}
	wantLevels := []string{"low", "medium", "high", "xhigh", "max"}
	if !slices.Equal(opus56.Thinking.Levels, wantLevels) {
		t.Errorf("Thinking.Levels = %v, want %v", opus56.Thinking.Levels, wantLevels)
	}

	const clientID = "test-opus56-models-endpoint"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(clientID, "claude", registry.GetClaudeModels())
	t.Cleanup(func() { reg.UnregisterClient(clientID) })

	gin.SetMode(gin.TestMode)
	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, coreauth.NewManager(nil, nil, nil))
	openaiHandler := openai.NewOpenAIAPIHandler(base)
	claudeHandler := claude.NewClaudeCodeAPIHandler(base)

	for _, tc := range []struct {
		name    string
		handler gin.HandlerFunc
		headers map[string]string
	}{
		{name: "OpenAI /v1/models", handler: openaiHandler.OpenAIModels},
		{name: "Claude /v1/models", handler: claudeHandler.ClaudeModels, headers: map[string]string{"Anthropic-Version": "2023-06-01"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := gin.New()
			engine.GET("/v1/models", tc.handler)
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			var payload struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &payload); errUnmarshal != nil {
				t.Fatalf("unmarshal /v1/models: %v", errUnmarshal)
			}
			found := slices.ContainsFunc(payload.Data, func(item struct {
				ID string `json:"id"`
			}) bool {
				return item.ID == "claude-opus-5-6"
			})
			if !found {
				t.Fatalf("claude-opus-5-6 missing from %s response: %s", tc.name, rec.Body.String())
			}
		})
	}
}

func TestClaudeOpus56RoutingAcrossAllRoutes(t *testing.T) {
	const clientID = "test-opus56-routing-claude-cred"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(clientID, "claude", registry.GetClaudeModels())
	t.Cleanup(func() { reg.UnregisterClient(clientID) })

	authManager := coreauth.NewManager(nil, nil, nil)
	stubExec := &opus56StubClaudeExecutor{}
	authManager.RegisterExecutor(stubExec)
	if _, errReg := authManager.Register(context.Background(), &coreauth.Auth{
		ID:       clientID,
		Provider: "claude",
		Status:   coreauth.StatusActive,
	}); errReg != nil {
		t.Fatalf("Register auth: %v", errReg)
	}

	gin.SetMode(gin.TestMode)
	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, authManager)
	claudeHandler := claude.NewClaudeCodeAPIHandler(base)
	openaiHandler := openai.NewOpenAIAPIHandler(base)
	responsesHandler := openai.NewOpenAIResponsesAPIHandler(base)

	engine := gin.New()
	engine.POST("/v1/messages", claudeHandler.ClaudeMessages)
	engine.POST("/v1/messages/count_tokens", claudeHandler.ClaudeCountTokens)
	engine.POST("/v1/chat/completions", openaiHandler.ChatCompletions)
	engine.POST("/v1/responses", responsesHandler.Responses)
	engine.GET("/v1/responses", responsesHandler.ResponsesWebsocket)

	for _, requestedModel := range []string{"claude-opus-5-6", "claude-opus-5-6[1m]"} {
		t.Run(requestedModel, func(t *testing.T) {
			httpRoutes := []struct {
				name string
				path string
				body string
			}{
				{
					name: "POST /v1/messages",
					path: "/v1/messages",
					body: fmt.Sprintf(`{"model":%q,"max_tokens":64,"messages":[{"role":"user","content":"say ok"}]}`, requestedModel),
				},
				{
					name: "POST /v1/messages/count_tokens",
					path: "/v1/messages/count_tokens",
					body: fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"say ok"}]}`, requestedModel),
				},
				{
					name: "POST /v1/chat/completions",
					path: "/v1/chat/completions",
					body: fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"say ok"}]}`, requestedModel),
				},
				{
					name: "POST /v1/responses",
					path: "/v1/responses",
					body: fmt.Sprintf(`{"model":%q,"input":"say ok"}`, requestedModel),
				},
			}

			for _, route := range httpRoutes {
				t.Run(route.name, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodPost, route.path, bytes.NewBufferString(route.body))
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					engine.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						t.Fatalf("%s (%s): status = %d, body = %s", route.name, requestedModel, rec.Code, rec.Body.String())
					}
				})
			}

			t.Run("GET /v1/responses websocket", func(t *testing.T) {
				var requests sync.WaitGroup
				httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					defer requests.Done()
					engine.ServeHTTP(w, r)
				}))
				defer func() {
					httpServer.Close()
					requests.Wait()
				}()

				wsURL := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/v1/responses"
				conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
				if errDial != nil {
					t.Fatalf("dial websocket: %v", errDial)
				}
				defer func() {
					_ = conn.Close()
				}()

				msg := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"say ok"}]}]}`, requestedModel)
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(msg)); errWrite != nil {
					t.Fatalf("write websocket message: %v", errWrite)
				}
				_, payload, errRead := conn.ReadMessage()
				if errRead != nil {
					t.Fatalf("read websocket message: %v", errRead)
				}
				if gotType := ojson.GetBytes(payload, "type").String(); gotType != "response.completed" {
					t.Fatalf("websocket response type = %q, want response.completed; payload = %s", gotType, payload)
				}
			})
		})
	}

	stubExec.mu.Lock()
	seen := append([]string(nil), stubExec.seenModels...)
	stubExec.mu.Unlock()
	if len(seen) != 10 {
		t.Fatalf("executor call count = %d, want 10 (5 routes x 2 models); seen = %v", len(seen), seen)
	}
	for _, model := range seen {
		if model != "claude-opus-5-6" {
			t.Errorf("executor received model %q, want claude-opus-5-6", model)
		}
	}
}
