package executor

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	codexNameTestCreated   = "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5.5\"}}\n\n"
	codexNameTestDelta     = "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"half\"}\n\n"
	codexNameTestCompleted = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}"
)

// codexStreamOutcome runs one Responses stream through the executor and
// reports whether a terminal payload reached the caller and whether an error did.
func codexStreamOutcome(t *testing.T, body string) (completed bool, failed bool) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	executor := NewCodexExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": server.URL, "api_key": "test"}}
	result, err := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gpt-5.5",
		Payload: []byte(`{"model":"gpt-5.5","input":"hello"}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response"), Stream: true})
	if err != nil {
		return false, true
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			failed = true
		}
		if bytes.Contains(chunk.Payload, []byte("response.completed")) {
			completed = true
		}
	}
	return completed, failed
}

// TestCodexExecutorExecuteStreamErrorEventNameIsNeverACleanEnd: an SSE event's
// fields take effect when the event ends, so an error name in the same event
// as a terminal's data, before or after it, makes the event an error. The
// executor must read the whole event before it commits the terminal, at the
// stream's start (where it may end the stream at once) and mid-stream.
func TestCodexExecutorExecuteStreamErrorEventNameIsNeverACleanEnd(t *testing.T) {
	for name, body := range map[string]string{
		"error after the data, at the start":           codexNameTestCreated + codexNameTestCompleted + "\nevent: error\n\n",
		"error after the data, mid-stream":             codexNameTestCreated + codexNameTestDelta + codexNameTestCompleted + "\nevent: error\n\n",
		"error before the data, at the start":          codexNameTestCreated + "event: error\n" + codexNameTestCompleted + "\n\n",
		"response.failed before the data, mid-stream":  codexNameTestCreated + codexNameTestDelta + "event: response.failed\n" + codexNameTestCompleted + "\n\n",
		"response.error after the data, a comment too": codexNameTestCreated + codexNameTestDelta + codexNameTestCompleted + "\n: note\nevent: response.error\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			completed, failed := codexStreamOutcome(t, body)
			if completed || !failed {
				t.Fatalf("completed %v, failed %v: want the terminal withheld and an error", completed, failed)
			}
		})
	}
	// Controls: the same streams with no error name, or with the event's own name, end clean.
	for name, body := range map[string]string{
		"no name, at the start":         codexNameTestCreated + codexNameTestCompleted + "\n\n",
		"no name, mid-stream":           codexNameTestCreated + codexNameTestDelta + codexNameTestCompleted + "\n\n",
		"its own name, mid-stream":      codexNameTestCreated + codexNameTestDelta + "event: response.completed\n" + codexNameTestCompleted + "\n\n",
		"no blank line, then the end":   codexNameTestCreated + codexNameTestDelta + codexNameTestCompleted + "\n",
		"the next event without blanks": codexNameTestCreated + codexNameTestDelta + codexNameTestCompleted + "\n" + codexNameTestDelta,
	} {
		t.Run("control: "+name, func(t *testing.T) {
			completed, failed := codexStreamOutcome(t, body)
			if !completed || failed {
				t.Fatalf("completed %v, failed %v: want a clean end", completed, failed)
			}
		})
	}
}
