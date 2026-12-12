package helps

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// scriptedUpstream answers one request the way a test says: hang before the
// headers, send headers and then nothing, or send some bytes and then stall.
// Every wait ends when the request's context does, as a real transport's would.
type scriptedUpstream struct {
	headers bool
	chunks  []string
	gaps    []time.Duration
	stall   bool
}

func (u scriptedUpstream) RoundTrip(req *http.Request) (*http.Response, error) {
	if !u.headers {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	reader, writer := io.Pipe()
	go func() {
		for i, chunk := range u.chunks {
			if i < len(u.gaps) && u.gaps[i] > 0 {
				select {
				case <-time.After(u.gaps[i]):
				case <-req.Context().Done():
					writer.CloseWithError(req.Context().Err())
					return
				}
			}
			if _, errWrite := writer.Write([]byte(chunk)); errWrite != nil {
				return
			}
		}
		if u.stall {
			<-req.Context().Done()
			writer.CloseWithError(req.Context().Err())
			return
		}
		writer.Close()
	}()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader, Request: req}, nil
}

func timedCredential(firstByte, silence string) *cliproxyauth.Auth {
	attrs := map[string]string{"api_key": "test-only-key"}
	if firstByte != "" {
		attrs[cliproxyauth.FirstByteTimeoutAttribute] = firstByte
	}
	if silence != "" {
		attrs[cliproxyauth.SilenceTimeoutAttribute] = silence
	}
	return &cliproxyauth.Auth{ID: "timed", Provider: "claude", Attributes: attrs}
}

func sendThroughGuard(t *testing.T, auth *cliproxyauth.Auth, upstream http.RoundTripper, read func(io.Reader) ([]byte, error)) ([]byte, error, time.Duration) {
	t.Helper()
	client := withCredentialTimeouts(&http.Client{Transport: upstream}, auth)
	req, errReq := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://upstream.test/v1/messages", strings.NewReader("{}"))
	if errReq != nil {
		t.Fatal(errReq)
	}
	start := time.Now()
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, errDo, time.Since(start)
	}
	defer func() { _ = resp.Body.Close() }()
	if read == nil {
		read = io.ReadAll
	}
	body, errRead := read(resp.Body)
	return body, errRead, time.Since(start)
}

func wantUpstreamTimeout(t *testing.T, err error, firstByte bool, limit time.Duration) {
	t.Helper()
	timeout, ok := cliproxyexecutor.AsUpstreamTimeoutError(err)
	if !ok {
		t.Fatalf("error = %v, want an upstream timeout", err)
	}
	if timeout.FirstByte != firstByte || timeout.Limit != limit {
		t.Fatalf("timeout = %+v, want first byte %t after %s", timeout, firstByte, limit)
	}
	if timeout.StatusCode() != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", timeout.StatusCode())
	}
}

func TestCredentialFirstByteTimeoutCutsAnUpstreamThatSendsNoHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, err, took := sendThroughGuard(t, timedCredential("30", ""), scriptedUpstream{}, nil)
		wantUpstreamTimeout(t, err, true, 30*time.Second)
		if took != 30*time.Second {
			t.Fatalf("cut after %s, want 30s", took)
		}
		if !strings.Contains(err.Error(), "upstream sent no first byte within 30s") {
			t.Fatalf("error text = %q", err.Error())
		}
	})
}

func TestCredentialFirstByteTimeoutCutsAnUpstreamThatSendsHeadersButNoBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, err, took := sendThroughGuard(t, timedCredential("30", "5"), scriptedUpstream{headers: true, stall: true}, nil)
		wantUpstreamTimeout(t, err, true, 30*time.Second)
		if took != 30*time.Second {
			t.Fatalf("cut after %s, want 30s", took)
		}
	})
}

func TestCredentialSilenceTimeoutEndsAStreamThatStallsMidAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := scriptedUpstream{headers: true, chunks: []string{"event: message_start\n\n", "event: ping\n\n"},
			gaps: []time.Duration{time.Second, 10 * time.Second}, stall: true}
		body, err, took := sendThroughGuard(t, timedCredential("30", "20"), upstream, nil)
		wantUpstreamTimeout(t, err, false, 20*time.Second)
		if string(body) != "event: message_start\n\nevent: ping\n\n" {
			t.Fatalf("body before the stall = %q", body)
		}
		if took != 31*time.Second {
			t.Fatalf("cut after %s, want 1s + 10s + 20s of silence = 31s", took)
		}
	})
}

func TestCredentialSilenceTimeoutLetsGapsShorterThanItPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := scriptedUpstream{headers: true, chunks: []string{"a", "b", "c"},
			gaps: []time.Duration{29 * time.Second, 19 * time.Second, 19 * time.Second}}
		body, err, _ := sendThroughGuard(t, timedCredential("30", "20"), upstream, nil)
		if err != nil || string(body) != "abc" {
			t.Fatalf("body = %q, err = %v; want the whole answer", body, err)
		}
	})
}

func TestCredentialSilenceTimeoutDoesNotCountASlowReaderAsUpstreamSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := scriptedUpstream{headers: true, chunks: []string{"a", "b", "c"}}
		slowReader := func(r io.Reader) ([]byte, error) {
			var out []byte
			buf := make([]byte, 1)
			for {
				n, errRead := r.Read(buf)
				out = append(out, buf[:n]...)
				if errors.Is(errRead, io.EOF) {
					return out, nil
				}
				if errRead != nil {
					return out, errRead
				}
				// The reader downstream pauses far longer than the silence
				// timeout between reads; the upstream had every byte ready.
				time.Sleep(time.Minute)
			}
		}
		body, err, _ := sendThroughGuard(t, timedCredential("30", "20"), upstream, slowReader)
		if err != nil || string(body) != "abc" {
			t.Fatalf("body = %q, err = %v; a slow reader must not be cut", body, err)
		}
	})
}

func TestCredentialWithoutTimeoutsKeepsItsClientUnchanged(t *testing.T) {
	client := &http.Client{Transport: scriptedUpstream{headers: true}}
	if got := withCredentialTimeouts(client, timedCredential("", "")); got != client {
		t.Fatal("a credential without timeouts must keep its client as it is")
	}
	if got := withCredentialTimeouts(client, nil); got != client {
		t.Fatal("no credential must keep the client as it is")
	}
}

func TestCredentialTimeoutsReachEveryUpstreamClientBuilder(t *testing.T) {
	auth := timedCredential("30", "20")
	cfg := &config.Config{}
	for name, client := range map[string]*http.Client{
		"utls":        NewUtlsHTTPClient(context.Background(), cfg, auth, 0),
		"proxy-aware": NewProxyAwareHTTPClient(context.Background(), cfg, auth, 0),
	} {
		if _, guarded := client.Transport.(*credentialTimeoutRoundTripper); !guarded {
			t.Errorf("%s client transport = %T, want the credential timeout guard outermost", name, client.Transport)
		}
	}
}
