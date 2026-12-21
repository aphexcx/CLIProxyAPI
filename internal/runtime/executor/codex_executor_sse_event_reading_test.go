package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// codexEventUsage receives every usage record the process publishes; a run reads the ones of its own auth.
var codexEventUsage struct {
	once    sync.Once
	records chan usage.Record
	runs    atomic.Int64
}

type codexEventUsagePlugin struct{}

func (codexEventUsagePlugin) HandleUsage(_ context.Context, record usage.Record) {
	select {
	case codexEventUsage.records <- record:
	default:
	}
}

// codexEventRecords returns the usage records published for authID so far. The queue delivers in order: a
// sentinel published after the run arrives after every record the run published.
func codexEventRecords(t *testing.T, authID string) []usage.Record {
	t.Helper()
	sentinel := authID + "-sentinel"
	usage.PublishRecord(context.Background(), usage.Record{Provider: "test-sentinel", AuthID: sentinel})
	var records []usage.Record
	deadline := time.After(10 * time.Second)
	for {
		select {
		case record := <-codexEventUsage.records:
			if record.AuthID == sentinel {
				return records
			}
			if record.AuthID == authID {
				records = append(records, record)
			}
		case <-deadline:
			t.Fatalf("the usage queue never delivered the sentinel for %s", authID)
		}
	}
}

const (
	codexEventModeStream   = "stream"
	codexEventModeBuffered = "stream with bootstrap buffering"
	codexEventModeExecute  = "non-stream"
	// codexEventCut marks a body whose connection breaks after it is written.
	codexEventCut = "\x00cut"
)

// codexEventOutcome is what one run of a body through one of the executor's readers left behind.
type codexEventOutcome struct {
	failed  bool
	records []usage.Record
	replay  bool
}

// runCodexEventBody sends body as the upstream's Responses stream through the executor (a Claude request, so a
// completed terminal writes the reasoning replay cache) and reports the outcome. A run that has not ended after
// twenty seconds fails the test: the executor hung.
func runCodexEventBody(t *testing.T, body, mode string) codexEventOutcome {
	t.Helper()
	codexEventUsage.once.Do(func() {
		codexEventUsage.records = make(chan usage.Record, 4096)
		usage.RegisterPlugin(codexEventUsagePlugin{})
	})
	run := codexEventUsage.runs.Add(1)
	authID := fmt.Sprintf("codex-event-reading-%d", run)
	session := fmt.Sprintf("codex-event-session-%d", run)
	cut := strings.HasSuffix(body, codexEventCut)
	body = strings.TrimSuffix(body, codexEventCut)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
		if !cut {
			return
		}
		w.(http.Flusher).Flush()
		if conn, _, errHijack := w.(http.Hijacker).Hijack(); errHijack == nil {
			_ = conn.Close()
		}
	}))
	cfg := &config.Config{}
	cfg.Codex.StreamBootstrapBuffering = mode == codexEventModeBuffered
	executor := NewCodexExecutor(cfg)
	auth := &cliproxyauth.Auth{ID: authID, Attributes: map[string]string{"base_url": server.URL, "api_key": "test"}}
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","metadata":{"user_id":"{\"device_id\":\"device-test\",\"account_uuid\":\"\",\"session_id\":\"` +
		session + `\"}"},"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: mode != codexEventModeExecute}

	done := make(chan bool, 1)
	go func() {
		if mode == codexEventModeExecute {
			_, errExecute := executor.Execute(context.Background(), auth, req, opts)
			done <- errExecute != nil
			return
		}
		result, errStream := executor.ExecuteStream(context.Background(), auth, req, opts)
		if errStream != nil {
			done <- true
			return
		}
		failed := false
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				failed = true
			}
		}
		done <- failed
	}()
	var outcome codexEventOutcome
	select {
	case outcome.failed = <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("%s: the executor did not end the stream within 20 s (it hung)", mode)
	}
	server.Close()
	outcome.records = codexEventRecords(t, authID)
	key := codexReasoningReplaySessionKey(context.Background(), sdktranslator.FormatClaude, req, opts, req.Payload)
	_, outcome.replay = internalcache.GetCodexReasoningReplayItems("gpt-5.4", key)
	return outcome
}

func codexEventBodies() (bodies map[string]string, controls map[string]string) {
	reasoning := `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"` + validCodexReasoningEncryptedContentForTestSeed(7) + `"}`
	message := `{"id":"m1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"half","annotations":[]}]}`
	usageJSON := `"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}`
	completedHead := `{"type":"response.completed","response":{"id":"resp_1","object":"response","created_at":0,"status":"completed","model":"gpt-5.4","output":[`
	completedTail := reasoning + `,` + message + `],` + usageJSON + `}}`
	completed := "data: " + completedHead + completedTail
	incomplete := `data: {"type":"response.incomplete","response":{"id":"resp_1","object":"response","created_at":0,"status":"incomplete","model":"gpt-5.4","incomplete_details":{"reason":"max_output_tokens"},"output":[` + message + `],` + usageJSON + `}}`
	created := `data: {"type":"response.created","response":{"id":"resp_1","object":"response","created_at":0,"status":"in_progress","model":"gpt-5.4","output":[]}}` + "\n\n"
	delta := `data: {"type":"response.output_text.delta","item_id":"m1","output_index":0,"content_index":0,"delta":"half"}`
	// The completed terminal split over more data lines than the bootstrap may hold, so its budget runs out
	// while the terminal's event is being read.
	split := "data: " + completedHead + "\n" + strings.Repeat("data: \n", 50) + "data: " + completedTail + "\n\n"
	bodies = map[string]string{
		"F5: an error name before the terminal's data":            created + "event: error\n" + completed + "\n\n",
		"F5: an error name after the terminal's data":             created + delta + "\n\n" + completed + "\nevent: error\n\n",
		"F5: the bootstrap budget runs out inside an error event": created + "event: error\n" + split,
		"F5: an error event with no data":                         created + "event: error\n\n" + completed + "\n\n",
		"F5: an error name after non-terminal data":               created + delta + "\nevent: error\n\n" + completed + "\n\n",
		"X1: an immediate incomplete terminal named an error":     incomplete + "\nevent: error\n\n",
		"X2: an empty data line, then an error name":              created + completed + "\ndata:\nevent: error\n\n",
		"the stream breaks inside the terminal's event":           created + completed + "\n" + codexEventCut,
	}
	controls = map[string]string{
		"a completed terminal":                    created + delta + "\n\n" + completed + "\n\n",
		"a completed terminal and no blank line":  created + delta + "\n" + completed + "\n",
		"a completed terminal, its name before":   created + "event: response.completed\n" + completed + "\n\n",
		"a completed terminal split over lines":   created + split,
		"a completed terminal, an empty data too": created + completed + "\ndata:\n\n",
	}
	return bodies, controls
}

// TestCodexErrorNamedEventsAreOneFailureOnEveryReader: an SSE event's fields take effect when it ends, so an error
// name anywhere in an event (before or after its data, with no data, or on a non-terminal) makes it an error. Every
// Codex SSE reader of the executor (the stream, with and without bootstrap buffering, and the non-stream Execute
// its compaction path uses) reads the terminal's whole event before anything commits it: the run ends in an error,
// publishes exactly one usage record, marked failed, and writes no reasoning replay entry.
func TestCodexErrorNamedEventsAreOneFailureOnEveryReader(t *testing.T) {
	internalcache.ClearCodexReasoningReplayCache()
	t.Cleanup(internalcache.ClearCodexReasoningReplayCache)
	bodies, controls := codexEventBodies()
	for _, mode := range []string{codexEventModeStream, codexEventModeBuffered, codexEventModeExecute} {
		for name, body := range bodies {
			t.Run(mode+"/"+name, func(t *testing.T) {
				outcome := runCodexEventBody(t, body, mode)
				if !outcome.failed {
					t.Errorf("the run ended clean: want an error")
				}
				if len(outcome.records) != 1 || !outcome.records[0].Failed {
					failed := make([]bool, len(outcome.records))
					for i, record := range outcome.records {
						failed[i] = record.Failed
					}
					t.Errorf("usage records (failed) = %v: want exactly one, marked failed", failed)
				}
				if outcome.replay {
					t.Errorf("a reasoning replay entry was written for a failed turn")
				}
			})
		}
		for name, body := range controls {
			t.Run(mode+"/control: "+name, func(t *testing.T) {
				outcome := runCodexEventBody(t, body, mode)
				if outcome.failed {
					t.Errorf("the run failed: want a clean end")
				}
				if len(outcome.records) != 1 || outcome.records[0].Failed {
					t.Errorf("usage records = %d (first failed %v): want exactly one, not failed", len(outcome.records),
						len(outcome.records) > 0 && outcome.records[0].Failed)
				}
				if !outcome.replay {
					t.Errorf("no reasoning replay entry for a completed turn (the check would see none either way)")
				}
			})
		}
	}
}

// TestCodexImageReadersFailAnErrorNamedEvent: the hosted image path reads its Responses stream the same way, in the
// non-stream and the stream reader: an error-named event is an error, never an image.
func TestCodexImageReadersFailAnErrorNamedEvent(t *testing.T) {
	completed := `data: {"type":"response.completed","response":{"output":[{"type":"image_generation_call","result":"AA==","output_format":"png"}]}}`
	bodies := map[string]string{
		"an error name before the terminal's data":   "event: error\n" + completed + "\n\n",
		"an error name after the terminal's data":    completed + "\nevent: error\n\n",
		"an error event with no data":                "event: error\n\n" + completed + "\n\n",
		"an empty data line, then an error name":     completed + "\ndata:\nevent: error\n\n",
		"control: a completed terminal":              completed + "\n\n",
		"control: a completed terminal, no blank":    completed + "\n",
		"control: a completed terminal, named first": "event: response.completed\n" + completed + "\n\n",
	}
	for _, stream := range []bool{false, true} {
		for name, body := range bodies {
			t.Run(fmt.Sprintf("stream=%v/%s", stream, name), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, body)
				}))
				defer server.Close()
				executor := NewCodexExecutor(&config.Config{})
				req := cliproxyexecutor.Request{Model: "custom-image", Payload: []byte(`{"model":"custom-image","prompt":"a cat"}`)}
				opts := codexOpenAIImageTestOptions(codexImagesGenerationsPath, stream)
				auth := newCodexOpenAIImageTestAuth(server.URL)
				var failed bool
				var output []byte
				if stream {
					result, errStream := executor.ExecuteStream(context.Background(), auth, req, opts)
					if errStream != nil {
						failed = true
					} else {
						for chunk := range result.Chunks {
							failed = failed || chunk.Err != nil
							output = append(output, chunk.Payload...)
						}
					}
				} else {
					resp, errExecute := executor.Execute(context.Background(), auth, req, opts)
					failed, output = errExecute != nil, resp.Payload
				}
				wantFailed := !strings.HasPrefix(name, "control: ")
				if failed != wantFailed {
					t.Fatalf("failed = %v, want %v (output %q)", failed, wantFailed, output)
				}
				if wantFailed && bytes.Contains(output, []byte("AA==")) {
					t.Fatalf("the image of an error-named event reached the caller: %q", output)
				}
			})
		}
	}
}
