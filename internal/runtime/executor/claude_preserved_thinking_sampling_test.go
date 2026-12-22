package executor

import (
	"bytes"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func captureClaudeReplaySampling(t *testing.T, route, model string, native bool, payload []byte, cfg *config.Config) []byte {
	t.Helper()
	server, upstream := newOneHourUpstream(t, nil)
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "key-replay", "base_url": server.URL}}
	executor := NewClaudeExecutor(cfg)
	req := cliproxyexecutor.Request{Model: model, Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: route == "stream"}
	if native {
		opts.Headers = claudeNativeHelperHeaders("claude-code-20250219,"+claudeNativeHelperCoreBetas, "identity")
	}
	switch route {
	case "execute":
		if _, err := executor.Execute(t.Context(), auth, req, opts); err != nil {
			t.Fatal(err)
		}
	case "stream":
		result, err := executor.ExecuteStream(t.Context(), auth, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
	case "count_tokens":
		// CountTokens estimates locally for custom origins, including this stub.
		if _, err := executor.countTokensUpstream(t.Context(), auth, req, opts); err != nil {
			t.Fatal(err)
		}
	}
	if got := upstream.count(); got != 1 {
		t.Fatalf("upstream requests = %d, want 1", got)
	}
	return upstream.body(0)
}

func TestClaudeExecutor_PreservedThinkingSamplingPayloadRules(t *testing.T) {
	const model = "claude-opus-5-6"
	rules := []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: model}},
		Params: map[string]any{"top_k": 7},
	}}
	for _, route := range []string{"execute", "stream", "count_tokens"} {
		for _, tc := range []struct {
			name    string
			rules   config.PayloadConfig
			present bool
			want    string
		}{
			{"override", config.PayloadConfig{Override: rules}, true, "7"},
			{"default_originally_present", config.PayloadConfig{Default: rules}, true, ""},
			{"default_originally_absent", config.PayloadConfig{Default: rules}, false, "7"},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				doc := ojson.NewDoc(preservedThinkingReplayPayload(model))
				_ = doc.Delete("thinking")
				if tc.present {
					_ = doc.Set("top_k", 40)
				}
				body := captureClaudeReplaySampling(t, route, model, false, doc.Bytes(), &config.Config{Payload: tc.rules})
				if ojson.GetBytes(body, "thinking.type").String() != "adaptive" {
					t.Fatal("expected synthesized adaptive thinking")
				}
				if got := ojson.GetBytes(body, "top_k").Raw; got != tc.want {
					t.Fatalf("top_k = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

func TestClaudeExecutor_PreservedThinkingSamplingWithoutSynthesis(t *testing.T) {
	const model = "claude-opus-5-6"
	for _, tc := range []struct {
		name string
		edit func(*ojson.Doc)
	}{
		{"caller_thinking", func(doc *ojson.Doc) { _ = doc.Set("thinking.type", "adaptive") }},
		{"no_signed_history", func(doc *ojson.Doc) { _ = doc.Delete("messages.1.content.0") }},
		{"forced_tool", func(doc *ojson.Doc) { _ = doc.Set("tool_choice.type", "any") }},
		{"other_model", func(doc *ojson.Doc) { _ = doc.Set("model", "claude-opus-5") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDoc(preservedThinkingReplayPayload(model))
			_ = doc.Delete("thinking")
			_ = doc.Set("top_k", 40)
			_ = doc.Set("temperature", 0.5)
			tc.edit(doc)
			// The original binding alone is the byte-for-byte baseline here.
			want := applyClaudePreservedThinkingBinding(bytes.Clone(doc.Bytes()))
			applyClaudePreservedThinkingBindingForUpstreamDoc(doc, false)
			if !bytes.Equal(doc.Bytes(), want) {
				t.Fatal("sampling changed without synthesizing thinking")
			}
		})
	}
}

func TestClaudeExecutor_PreservedThinkingSampling(t *testing.T) {
	var models []string
	for _, base := range []string{"claude-opus-5-5", "claude-opus-5-6", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-fable-5-1", "claude-fable-5-2"} {
		models = append(models, base, base+"[1m]")
	}
	cases := []struct {
		name   string
		native bool
		field  string
		value  float64
		keep   bool
	}{
		{"non_native_temperature", false, "temperature", 1, false},
		{"non_native_top_p", false, "top_p", 0.95, false},
		{"native_temperature", true, "temperature", 0.5, false},
		{"native_top_p", true, "top_p", 0.9, false},
		{"native_allowed_temperature", true, "temperature", 1, true},
		{"native_allowed_top_p", true, "top_p", 0.95, true},
	}
	for _, route := range []string{"execute", "stream", "count_tokens"} {
		for _, model := range models {
			for _, tc := range cases {
				t.Run(route+"/"+model+"/"+tc.name, func(t *testing.T) {
					doc := ojson.NewDoc(preservedThinkingReplayPayload(model))
					_ = doc.Delete("thinking")
					if tc.native && route != "count_tokens" {
						_ = doc.Set("metadata.user_id", claudeNativeHelperUserID)
					}
					_ = doc.Set("top_k", 40)
					_ = doc.Set(tc.field, tc.value)
					body := captureClaudeReplaySampling(t, route, model, tc.native, doc.Bytes(), &config.Config{})
					if !bytes.Contains(body, []byte(preservedThinkingTestSignature)) ||
						ojson.GetBytes(body, "thinking.type").String() != "adaptive" ||
						ojson.GetBytes(body, "thinking.block_binding.prefix_mismatch_behavior").String() != "drop_block" {
						t.Fatal("expected signed history with a synthesized adaptive binding")
					}
					if got := ojson.GetBytes(body, "top_k"); got.Exists() {
						t.Errorf("top_k = %s, want absent", got.Raw)
					}
					if got := ojson.GetBytes(body, tc.field); got.Exists() != tc.keep || (tc.keep && got.Num != tc.value) {
						t.Errorf("%s = %q, input %v, want retained = %t", tc.field, got.Raw, tc.value, tc.keep)
					}
				})
			}
		}
	}
}
