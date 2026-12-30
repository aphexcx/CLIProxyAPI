package executor

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Every Claude request path asks a refused connect again on the same credential,
// with the finished request: the same bytes and headers as the refused one.
func TestClaudeExecutorAsksARefusedConnectAgainOnAllPaths(t *testing.T) {
	for _, mode := range []string{"execute", "stream", "count_tokens"} {
		for _, encoding := range []string{"", "gzip"} {
			t.Run(mode+"/"+encoding, func(t *testing.T) {
				var bodies [][]byte
				var headers []http.Header
				transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					wire, errRead := io.ReadAll(req.Body)
					if errRead != nil {
						t.Fatal(errRead)
					}
					bodies, headers = append(bodies, wire), append(headers, req.Header.Clone())
					if len(bodies) <= 2 {
						return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
					}
					return &http.Response{
						StatusCode: http.StatusTeapot,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"type":"error"}`)),
						Request:    req,
					}, nil
				})
				ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(transport))
				auth := &cliproxyauth.Auth{
					ID:         "connect-retry-test",
					Attributes: map[string]string{"api_key": "sk-ant-oat-connect-retry"},
					Metadata:   claudeOAuthTestMetadata(),
				}
				cfg, pause := claudeCompressionConfig(t), 1
				cfg.Claude.UpstreamRequestCompression = encoding == "gzip"
				cfg.ConnectPauseMS = &pause
				request := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: claudeCompressionPayload()}
				options := cliproxyexecutor.Options{Stream: mode == "stream", SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude}
				executor := NewClaudeExecutor(cfg)
				var errSend error
				switch mode {
				case "execute":
					_, errSend = executor.Execute(ctx, auth, request, options)
				case "stream":
					_, errSend = executor.ExecuteStream(ctx, auth, request, options)
				case "count_tokens":
					_, errSend = executor.CountTokens(ctx, auth, request, options)
				}
				if errSend == nil || len(bodies) != 3 {
					t.Fatalf("%d sends, error %v, want two refused connects and then the upstream's answer", len(bodies), errSend)
				}
				if got := headers[0].Get("Content-Encoding"); got != encoding || len(bodies[0]) == 0 {
					t.Fatalf("first send: encoding %q with %d bytes, want %q", got, len(bodies[0]), encoding)
				}
				for i := 1; i < len(bodies); i++ {
					if !bytes.Equal(bodies[i], bodies[0]) || len(headers[i]) != len(headers[0]) {
						t.Fatalf("send %d is not the refused request again", i+1)
					}
					for key, values := range headers[0] {
						if !slices.Equal(headers[i][key], values) {
							t.Fatalf("send %d header %s = %q, want %q", i+1, key, headers[i][key], values)
						}
					}
				}
			})
		}
	}
}
