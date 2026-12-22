package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeOpus56Helpers(t *testing.T) {
	tests := []struct {
		model               string
		wantOpus56          bool
		wantPreserved       bool
		wantProgressDisplay bool
		wantPerTurnEffort   bool
		wantPerTurnTiming   bool
	}{
		{
			model:               "claude-opus-5-6",
			wantOpus56:          true,
			wantPreserved:       true,
			wantProgressDisplay: true,
			wantPerTurnEffort:   true,
			wantPerTurnTiming:   true,
		},
		{
			model:               "claude-opus-5-6[1m]",
			wantOpus56:          true,
			wantPreserved:       true,
			wantProgressDisplay: true,
			wantPerTurnEffort:   true,
			wantPerTurnTiming:   true,
		},
		{
			model:               "anthropic/claude-opus-5-6",
			wantOpus56:          true,
			wantPreserved:       true,
			wantProgressDisplay: true,
			wantPerTurnEffort:   true,
			wantPerTurnTiming:   true,
		},
		{
			model:               "CLAUDE-OPUS-5-6[1m]",
			wantOpus56:          true,
			wantPreserved:       true,
			wantProgressDisplay: true,
			wantPerTurnEffort:   true,
			wantPerTurnTiming:   true,
		},
		{
			model:               "claude-opus-5-60",
			wantOpus56:          false,
			wantPreserved:       false,
			wantProgressDisplay: false,
			wantPerTurnEffort:   false,
			wantPerTurnTiming:   false,
		},
		{
			model:               "claude-opus-5-60[1m]",
			wantOpus56:          false,
			wantPreserved:       false,
			wantProgressDisplay: false,
			wantPerTurnEffort:   false,
			wantPerTurnTiming:   false,
		},
		{
			model:               "claude-opus-5",
			wantOpus56:          false,
			wantPreserved:       false,
			wantProgressDisplay: false,
			wantPerTurnEffort:   false,
			wantPerTurnTiming:   false,
		},
		{
			model:               "claude-opus-5[1m]",
			wantOpus56:          false,
			wantPreserved:       false,
			wantProgressDisplay: false,
			wantPerTurnEffort:   false,
			wantPerTurnTiming:   false,
		},
		{
			model:               "claude-opus-5-6-20261221",
			wantOpus56:          false,
			wantPreserved:       false,
			wantProgressDisplay: false,
			wantPerTurnEffort:   false,
			wantPerTurnTiming:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			if got := isClaudeOpus56Model(tt.model); got != tt.wantOpus56 {
				t.Errorf("isClaudeOpus56Model(%q) = %v, want %v", tt.model, got, tt.wantOpus56)
			}
			if got := isClaudePreservedThinkingModel(tt.model); got != tt.wantPreserved {
				t.Errorf("isClaudePreservedThinkingModel(%q) = %v, want %v", tt.model, got, tt.wantPreserved)
			}
			if got := claudeModelUsesProgressDisplay(tt.model); got != tt.wantProgressDisplay {
				t.Errorf("claudeModelUsesProgressDisplay(%q) = %v, want %v", tt.model, got, tt.wantProgressDisplay)
			}
			if got := claudeModelHasPerTurnEffort(tt.model); got != tt.wantPerTurnEffort {
				t.Errorf("claudeModelHasPerTurnEffort(%q) = %v, want %v", tt.model, got, tt.wantPerTurnEffort)
			}
			if got := claudeModelHasPerTurnTiming(tt.model); got != tt.wantPerTurnTiming {
				t.Errorf("claudeModelHasPerTurnTiming(%q) = %v, want %v", tt.model, got, tt.wantPerTurnTiming)
			}
		})
	}

	if isClaudeOpus56Model("claude-opus-5-5") {
		t.Error("isClaudeOpus56Model matched claude-opus-5-5")
	}
	if isClaudeOpus55Model("claude-opus-5-6") {
		t.Error("isClaudeOpus55Model matched claude-opus-5-6")
	}
}

func TestClaudeOpus56PreservedThinkingDisplayAndPerTurnBetas(t *testing.T) {
	for _, model := range []string{"claude-opus-5-6", "claude-opus-5-6[1m]"} {
		t.Run(model, func(t *testing.T) {
			signedHistory := []byte(`{"model":"` + model + `","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"step","signature":"sig-123"},{"type":"text","text":"hi"}]},{"role":"user","content":"next"}]}`)
			bound := applyClaudePreservedThinkingBinding(signedHistory)
			if got := ojson.GetBytes(bound, "thinking.type").String(); got != "adaptive" {
				t.Errorf("preserved thinking type = %q, want adaptive; body=%s", got, bound)
			}
			if got := ojson.GetBytes(bound, "thinking.block_binding.prefix_mismatch_behavior").String(); got != "drop_block" {
				t.Errorf("prefix_mismatch_behavior = %q, want drop_block; body=%s", got, bound)
			}

			displayed := applyClaudeCloakThinkingDisplay([]byte(`{"model":"`+model+`","thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`), false)
			if got := ojson.GetBytes(displayed, "thinking.display").String(); got != "updates" {
				t.Errorf("thinking.display = %q, want updates; body=%s", got, displayed)
			}

			timingBody := []byte(`{"model":"` + model + `","output_config":{"timing":{"type":"enabled"}},"messages":[{"role":"user","content":"hi"}]}`)
			if !claudeIncludePerTurnControl(timingBody, nil) {
				t.Errorf("claudeIncludePerTurnControl(%s) = false, want true", model)
			}
			if !claudeIncludePerTurnTiming(timingBody, nil) {
				t.Errorf("claudeIncludePerTurnTiming(%s) = false, want true", model)
			}
			betas := claudeCodeCLIBetas(displayed, nil, true)
			for _, wantBeta := range []string{
				claudePerTurnControlBeta,
				claudeThinkingBindingBeta,
				claudeThinkingDisplayUpdatesBeta,
			} {
				if !strings.Contains(betas, wantBeta) {
					t.Errorf("claudeCodeCLIBetas missing %s: %s", wantBeta, betas)
				}
			}
		})
	}
}

func TestApplyCloaking_Opus56NoRefusalFallback(t *testing.T) {
	cfg := &config.Config{
		Claude: config.ClaudeConfig{ServerSideFallback: true},
		ClaudeKey: []config.ClaudeKey{{
			APIKey: "sk-ant-oat-opus56-test",
			Cloak:  &config.CloakConfig{},
		}},
	}
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "sk-ant-oat-opus56-test"}}

	for _, model := range []string{"claude-opus-5-6", "claude-opus-5-6[1m]"} {
		t.Run(model, func(t *testing.T) {
			payload := []byte(`{"model":"` + model + `","thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"test"}]}`)
			body, cloaked, err := applyCloaking(context.Background(), cfg, auth, payload, "sk-ant-oat-opus56-test", false, true)
			if err != nil {
				t.Fatalf("applyCloaking: %v", err)
			}
			if !cloaked {
				t.Fatal("expected request to be cloaked")
			}
			if ojson.GetBytes(body, "fallbacks").Exists() {
				t.Fatalf("unexpected refusal fallback on %s: %s", model, ojson.GetBytes(body, "fallbacks").Raw)
			}
			if got := ojson.GetBytes(body, "thinking.display").String(); got != "updates" {
				t.Errorf("thinking.display = %q, want updates", got)
			}
		})
	}

	t.Run("reconcile removes Opus 5.5 cloak fallback on rewrite to Opus 5.6", func(t *testing.T) {
		before := []byte(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"billing"}]}`)
		cloaked := []byte(`{"model":"claude-opus-5-5","fallbacks":[{"model":"claude-opus-4-8"}],"system":[{"type":"text","text":"billing"}]}`)
		state := captureClaudeCodeFableState(before, cloaked, true)
		rewritten := []byte(`{"model":"claude-opus-5-6","fallbacks":[{"model":"claude-opus-4-8"}],"system":[{"type":"text","text":"billing"}]}`)
		got := reconcileClaudeCodeFableModelAfterPayload(rewritten, state, false, false, true, false)
		if ojson.GetBytes(got, "fallbacks").Exists() {
			t.Fatalf("fallback survived model rewrite to claude-opus-5-6: %s", ojson.GetBytes(got, "fallbacks").Raw)
		}
	})
}

func TestClaudeExecutor_Opus56FastModeForwarded(t *testing.T) {
	var seenBody []byte
	var seenHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		seenHeaders = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"invalid_request_error","message":"fast mode is not supported for claude-opus-5-6"}}`)),
			Request:    req,
		}, nil
	})
	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := directClaudeOAuthAuth()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	payload := []byte(`{"model":"claude-opus-5-6","speed":"fast","messages":[{"role":"user","content":"hello"}]}`)

	_, errExec := NewClaudeExecutor(&config.Config{}).Execute(execCtx, auth, cliproxyexecutor.Request{
		Model:   "claude-opus-5-6",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
	})
	if errExec == nil {
		t.Fatal("expected upstream 400 refusal to reach caller")
	}
	var termErr *cliproxyexecutor.RequestTerminatedError
	if !errors.As(errExec, &termErr) {
		t.Fatalf("expected RequestTerminatedError forwarding upstream refusal, got %T: %v", errExec, errExec)
	}
	if termErr.HTTPStatus != http.StatusBadRequest {
		t.Errorf("HTTPStatus = %d, want 400", termErr.HTTPStatus)
	}
	if !strings.Contains(string(termErr.Body), "fast mode is not supported for claude-opus-5-6") {
		t.Errorf("caller response body = %q, want upstream refusal preserved", string(termErr.Body))
	}
	if got := ojson.GetBytes(seenBody, "model").String(); got != "claude-opus-5-6" {
		t.Errorf("upstream model = %q, want claude-opus-5-6", got)
	}
	if got := ojson.GetBytes(seenBody, "speed").String(); got != "fast" {
		t.Errorf("upstream speed = %q, want fast", got)
	}
	if betas := strings.Join(helps.HeaderValuesCaseInsensitive(seenHeaders, "Anthropic-Beta"), ","); !strings.Contains(betas, claudeFastModeBeta) {
		t.Errorf("Anthropic-Beta = %q, want %s", betas, claudeFastModeBeta)
	}
}

func TestClaudeExecutor_Opus56PayloadBarrierOrdering(t *testing.T) {
	cfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{
				Entrypoint:         "sdk-cli",
				SystemPromptPrefix: "Static prefix before payload barrier.",
			},
		},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: "claude-opus-5-6", Protocol: "claude"}},
					Params: map[string]any{
						"thinking.display": "summarized",
						"system.2.text":    "Overridden by user payload rule",
					},
				},
			},
			Filter: []config.PayloadFilterRule{
				{
					Models: []config.PayloadModelRule{{Name: "claude-opus-5-6", Protocol: "claude"}},
					Params: []string{"thinking.block_binding"},
				},
			},
		},
	}

	var seenBody []byte
	var seenHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		seenHeaders = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_opus56_barrier","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})
	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := directClaudeOAuthAuth()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	payload := []byte(`{"model":"claude-opus-5-6","thinking":{"type":"adaptive"},"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"step","signature":"sig-opus56"},{"type":"text","text":"prev"}]},{"role":"user","content":"hello"}]}`)

	_, errExec := NewClaudeExecutor(cfg).Execute(execCtx, auth, cliproxyexecutor.Request{
		Model:   "claude-opus-5-6",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
	})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if got := ojson.GetBytes(seenBody, "thinking.display").String(); got != "summarized" {
		t.Errorf("thinking.display = %q, want user payload override summarized", got)
	}
	if ojson.GetBytes(seenBody, "thinking.block_binding").Exists() {
		t.Errorf("thinking.block_binding was restored after payload filter: %s", ojson.GetBytes(seenBody, "thinking").Raw)
	}
	if got := ojson.GetBytes(seenBody, "system.2.text").String(); got != "Overridden by user payload rule" {
		t.Errorf("system.2.text = %q, want user payload override to remain the final semantic barrier", got)
	}
	if ojson.GetBytes(seenBody, "fallbacks").Exists() {
		t.Errorf("unexpected fallback on claude-opus-5-6: %s", ojson.GetBytes(seenBody, "fallbacks").Raw)
	}
	if betas := strings.Join(helps.HeaderValuesCaseInsensitive(seenHeaders, "Anthropic-Beta"), ","); !strings.Contains(betas, claudePerTurnControlBeta) {
		t.Errorf("Anthropic-Beta = %q, want %s", betas, claudePerTurnControlBeta)
	}
}
