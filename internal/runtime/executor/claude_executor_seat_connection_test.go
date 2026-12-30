package executor

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const seatConnectionStream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_seat","type":"message","role":"assistant","content":[],"model":"claude-opus-5","stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n" +
	"event: content_block_start\n" +
	`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
	"event: content_block_stop\n" +
	`data: {"type":"content_block_stop","index":0}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}` + "\n\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

type flushingEncoder interface {
	io.WriteCloser
	Flush() error
}

// encodeSeatStream returns the encoded events, and what the encoder still owes
// after the last of them (a final block, a checksum).
func encodeSeatStream(t *testing.T, encoding string) (events, tail []byte) {
	t.Helper()
	var encoded bytes.Buffer
	var encoder flushingEncoder
	switch encoding {
	case "":
		return []byte(seatConnectionStream), nil
	case "gzip":
		encoder = gzip.NewWriter(&encoded)
	case "br":
		encoder = brotli.NewWriter(&encoded)
	case "zstd":
		zstdEncoder, errEncoder := zstd.NewWriter(&encoded)
		if errEncoder != nil {
			t.Fatal(errEncoder)
		}
		encoder = zstdEncoder
	}
	if _, errWrite := io.WriteString(encoder, seatConnectionStream); errWrite != nil {
		t.Fatal(errWrite)
	}
	if errFlush := encoder.Flush(); errFlush != nil {
		t.Fatal(errFlush)
	}
	events = bytes.Clone(encoded.Bytes())
	if errClose := encoder.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	return events, bytes.Clone(encoded.Bytes()[len(events):])
}

// TestClaudeExecutorSeatCallsShareAConnection sends calls through the executor over
// a seat's round tripper. The stream loop leaves at message_stop, the handler then
// cancels the request, and the end of the answer arrives only after both: the next
// call still finds the connection, for every path and every body encoding.
func TestClaudeExecutorSeatCallsShareAConnection(t *testing.T) {
	for _, path := range []struct {
		name   string
		format sdktranslator.Format
		body   string
		stream bool
	}{
		{"stream", sdktranslator.FormatClaude, `{"model":"claude-opus-5","messages":[{"role":"user","content":"hi"}],"stream":true}`, true},
		{"translated stream", sdktranslator.FormatOpenAIResponse, `{"model":"claude-opus-5","input":"hi","stream":true}`, true},
		{"whole answer", sdktranslator.FormatOpenAIResponse, `{"model":"claude-opus-5","input":"hi"}`, false},
	} {
		for _, encoding := range []string{"", "gzip", "br", "zstd"} {
			t.Run(path.name+"/"+encoding, func(t *testing.T) {
				events, tail := encodeSeatStream(t, encoding)
				letGo := make(chan struct{}, 2)
				var dials atomic.Int32
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					if encoding != "" {
						w.Header().Set("Content-Encoding", encoding)
					}
					_, _ = w.Write(events)
					w.(http.Flusher).Flush()
					if path.stream {
						select {
						case <-letGo:
						case <-r.Context().Done():
							return
						}
					}
					_, _ = w.Write(tail)
				}))
				server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
					if state == http.StateNew {
						dials.Add(1)
					}
				}
				server.Start()
				defer server.Close()

				pool := &http.Transport{DisableCompression: true}
				defer pool.CloseIdleConnections()
				kept := make(chan error, 2)
				auth := &cliproxyauth.Auth{
					ID:         "seat",
					Provider:   "claude",
					Attributes: map[string]string{"base_url": server.URL},
					Metadata:   map[string]any{"access_token": "sk-ant-oat-made-up", "account_uuid": "11111111-2222-4333-8444-555555555555"},
				}
				exec := NewClaudeExecutor(&config.Config{})
				for call := 1; call <= 2; call++ {
					ctx, cancel := context.WithCancel(context.WithValue(context.Background(), "cliproxy.roundtripper", helps.NewClaudeSeatRoundTripper(pool)))
					ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{PutIdleConn: func(err error) { kept <- err }})
					req := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(path.body)}
					opts := cliproxyexecutor.Options{SourceFormat: path.format, ResponseFormat: path.format}
					if path.stream {
						result, errStream := exec.ExecuteStream(ctx, auth, req, opts)
						if errStream != nil {
							t.Fatalf("call %d: ExecuteStream() error = %v", call, errStream)
						}
						var answer strings.Builder
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								t.Fatalf("call %d: chunk error = %v", call, chunk.Err)
							}
							answer.Write(chunk.Payload)
						}
						if !strings.Contains(answer.String(), "message_stop") && !strings.Contains(answer.String(), "response.completed") {
							t.Fatalf("call %d: no last event in %q", call, answer.String())
						}
						cancel()
						letGo <- struct{}{}
					} else if _, errExecute := exec.Execute(ctx, auth, req, opts); errExecute != nil {
						t.Fatalf("call %d: Execute() error = %v", call, errExecute)
					}
					cancel()
					select {
					case errKept := <-kept:
						if errKept != nil {
							t.Fatalf("call %d: connection was not kept: %v", call, errKept)
						}
					case <-time.After(10 * time.Second):
						t.Fatalf("call %d: connection was not kept", call)
					}
				}
				if got := dials.Load(); got != 1 {
					t.Fatalf("two calls dialed %d times, want 1", got)
				}
			})
		}
	}
}
