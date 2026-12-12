package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// An outside credential's mid-stream SSE error event carries the upstream's
// own text. It reaches no payload a caller can read, in the native Claude
// stream or in a translated one; the stream still ends with an error.
func TestOutsideCredentialStreamErrorEventReachesNoPayload(t *testing.T) {
	marker := fmt.Sprintf("outside-sse-marker-%d", time.Now().UnixNano())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\n"+
			`data: {"type":"message_start","message":{"id":"msg_outside","type":"message","role":"assistant","content":[],"model":"claude-3-5-sonnet-20241022","stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1}}}`+"\n\n")
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "event: error\n"+
			`data: {"type":"error","error":{"type":"overloaded_error","message":"balancer `+marker+` overloaded"}}`+"\n\n")
	}))
	t.Cleanup(server.Close)

	payloads := map[string]string{
		"claude":          `{"model":"claude-3-5-sonnet-20241022","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		"openai":          `{"model":"claude-3-5-sonnet-20241022","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		"openai-response": `{"model":"claude-3-5-sonnet-20241022","stream":true,"input":"hi"}`,
	}
	cases := []struct {
		format      string
		outside     bool
		wantInChunk bool
	}{
		{format: "claude", outside: true},
		{format: "openai", outside: true},
		{format: "openai-response", outside: true},
		// A credential not marked outside keeps today's stream.
		{format: "claude", outside: false, wantInChunk: true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s outside=%t", tc.format, tc.outside), func(t *testing.T) {
			attrs := map[string]string{"api_key": "key-123", "base_url": server.URL}
			if tc.outside {
				attrs[cliproxyauth.OutsideAttribute] = "true"
			}
			auth := &cliproxyauth.Auth{ID: "outside-stream-" + tc.format, Provider: "claude", Attributes: attrs}
			executor := NewClaudeExecutor(&config.Config{})
			result, errStream := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "claude-3-5-sonnet-20241022",
				Payload: []byte(payloads[tc.format]),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString(tc.format), Stream: true})
			if errStream != nil {
				t.Fatalf("ExecuteStream: %v", errStream)
			}
			var sawErr, sawMarker bool
			var seen strings.Builder
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					sawErr = true
				}
				seen.Write(chunk.Payload)
				if strings.Contains(string(chunk.Payload), marker) {
					sawMarker = true
				}
			}
			if sawMarker != tc.wantInChunk {
				t.Fatalf("marker in a payload = %t, want %t; payloads:\n%s", sawMarker, tc.wantInChunk, seen.String())
			}
			if !sawErr {
				t.Fatal("the stream did not end with an error")
			}
		})
	}
}
