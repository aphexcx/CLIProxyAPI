package claude

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestParseOAuthUsage(t *testing.T) {
	reset := time.Date(2026, 11, 2, 2, 59, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, body string
		want       map[string]OAuthUsageWindow
		fail       bool
	}{
		{"top-level name skipped with account windows retained", `{"five_hour":{"utilization":12.5,"resets_at":"2026-11-02T02:59:00Z"},"seven_day":{"utilization":100,"resets_at":"2026-11-02T02:59:00Z"},"limits":[{"display_name":"Fable","percent":100.5,"resets_at":"2026-11-02T02:59:00Z"}]}`, map[string]OAuthUsageWindow{"five_hour": {Utilization: 12.5, ResetsAt: reset}, "seven_day": {Utilization: 100, ResetsAt: reset}}, false},
		{"top-level zero skipped", `{"limits":[{"display_name":"Fable","percent":0,"resets_at":"2026-11-02T02:59:00.000Z"}]}`, map[string]OAuthUsageWindow{}, false},
		{"zero is valid", `{"limits":[{"scope":{"model":{"display_name":"Fable"}},"percent":0,"resets_at":"2026-11-02T02:59:00.000Z"}]}`, map[string]OAuthUsageWindow{"Fable": {Utilization: 0, ResetsAt: reset}}, false},
		{"missing utilization is not room", `{"five_hour":null,"limits":[{"scope":{"model":{"display_name":"Fable"}},"resets_at":"2026-11-02T02:59:00Z"}]}`, nil, true},
		{"invalid reset and negative usage", `{"five_hour":{"utilization":99,"resets_at":"invalid"},"seven_day":{"utilization":-1,"resets_at":"2026-11-02T02:59:00Z"}}`, nil, true},
		{"invalid longer model window rejects the snapshot", `{"limits":[{"scope":{"model":{"display_name":"Fable"}},"percent":100,"resets_at":"2026-11-02T02:59:00Z"},{"scope":{"model":{"display_name":"Additional"}},"percent":100,"resets_at":"invalid"}]}`, nil, true},
		{"invalid percent does not fall back", `{"limits":[{"scope":{"model":{"display_name":"Fable"}},"percent":-1,"utilization":100,"resets_at":"2026-11-02T02:59:00Z"}]}`, nil, true},
		{"reserved name", `{"limits":[{"scope":{"model":{"display_name":"five_hour"}},"percent":100,"resets_at":"2026-11-02T02:59:00Z"}]}`, map[string]OAuthUsageWindow{}, false},
		{"malformed", `{"secret":`, nil, true},
		{"null", `null`, nil, true},
		{"wrong percentage type", `{"five_hour":{"utilization":"secret"}}`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, errParse := parseOAuthUsage([]byte(tc.body))
			if (errParse != nil) != tc.fail || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("windows=%v err=%v, want %v fail=%v", got, errParse, tc.want, tc.fail)
			}
			if errParse != nil && strings.Contains(errParse.Error(), "secret") {
				t.Fatal("body leaked into error")
			}
		})
	}
}

func TestParseOAuthUsageNullResetRetainsUtilization(t *testing.T) {
	for i, body := range []string{
		`{"five_hour":{"utilization":0,"resets_at":null}}`,
		`{"five_hour":{"utilization":100,"resets_at":null}}`,
	} {
		windows, errParse := parseOAuthUsage([]byte(body))
		window, present := windows["five_hour"]
		if errParse != nil || !present || window.Utilization != float64(i*100) || !window.ResetsAt.IsZero() {
			t.Fatalf("null reset lost reported usage: windows=%v err=%v", windows, errParse)
		}
	}
}

func TestFetchOAuthUsageRejectsInvalidWindow(t *testing.T) {
	for _, body := range []string{
		`{"five_hour":{"resets_at":"2026-11-02T02:59:00Z"}}`,
		`{"five_hour":{"utilization":100,"resets_at":"invalid-secret"}}`,
		`{"limits":[{"scope":{"model":{"display_name":"Fable"}},"percent":-1,"utilization":100}]}`,
	} {
		auth := &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(req, body), nil
		})}}
		windows, _, errFetch := auth.FetchOAuthUsageSnapshot(context.Background(), "fixture")
		if errFetch == nil || windows != nil {
			t.Fatal("invalid usage was accepted as a complete recovery observation")
		}
		if strings.Contains(errFetch.Error(), "secret") {
			t.Fatal("usage body leaked into parser error")
		}
	}
}

func TestFetchOAuthUsageCurrentTokenOnly(t *testing.T) {
	calls := 0
	auth := &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != UsageURL || req.Method != http.MethodGet || req.Body != nil {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		if req.Header.Get("Authorization") != "Bearer test-access" || req.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" {
			t.Fatal("usage headers missing")
		}
		if _, ok := req.Context().Deadline(); ok {
			t.Fatal("usage read added a deadline")
		}
		return jsonResponse(req, `{"limits":[{"scope":{"model":{"display_name":"Fable"}},"percent":100,"resets_at":"2026-11-02T02:59:00Z"}],"extra_usage":{"used_credits":12},"iguana_necktie":{"remaining_dollars":37}}`), nil
	})}}
	windows, usage, errFetch := auth.FetchOAuthUsageSnapshot(context.Background(), "test-access")
	if errFetch != nil || calls != 1 || windows["Fable"].Utilization != 100 {
		t.Fatalf("calls=%d windows=%v err=%v", calls, windows, errFetch)
	}
	if !strings.Contains(string(usage), `"used_credits":12`) || !strings.Contains(string(usage), `"remaining_dollars":37`) {
		t.Fatal("usage snapshot discarded optional balances")
	}
}

// The provider lists grants only to a read that names the Claude Code CLI:
// the same URL with User-Agent axios/1.15.2 or claude-code/<version> answers
// eligible false, ineligible_reason "surface", and no grants.
func TestFetchLimitResetStatusSendsClaudeCodeCLIRead(t *testing.T) {
	calls := 0
	fixture, errRead := os.ReadFile("testdata/limit_resets_eligible.json")
	if errRead != nil {
		t.Fatal(errRead)
	}
	auth := &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1" || req.Method != http.MethodGet || req.Body != nil {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		want := map[string]string{
			"Authorization":  "Bearer fixture-only",
			"Anthropic-Beta": "oauth-2025-04-20",
			"User-Agent":     "claude-cli/2.1.332 (external, cli)",
			"Accept":         "application/json, text/plain, */*",
			"Cache-Control":  "no-cache",
		}
		for key, value := range want {
			if got := req.Header.Get(key); got != value {
				t.Fatalf("header %s = %q, want %q", key, got, value)
			}
		}
		if _, deadline := req.Context().Deadline(); deadline {
			t.Fatal("added response deadline")
		}
		for _, key := range []string{"X-App", "X-Client-Version", "Anthropic-Version", "X-Stainless-Package-Version"} {
			if req.Header.Get(key) != "" {
				t.Fatalf("unexpected client/version header %s", key)
			}
		}
		return jsonResponse(req, string(fixture)), nil
	})}}
	usage, err := auth.FetchLimitResetStatus(context.Background(), "fixture-only", LimitResetUserAgent("2.1.332"))
	if err != nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	var answer struct {
		CedarEmber struct {
			Eligible bool              `json:"eligible"`
			Grants   []json.RawMessage `json:"grants"`
		} `json:"cedar_ember"`
	}
	if errDecode := json.Unmarshal(usage, &answer); errDecode != nil || !answer.CedarEmber.Eligible || len(answer.CedarEmber.Grants) != 2 {
		t.Fatalf("reset status lost the grants: err=%v answer=%+v", errDecode, answer)
	}
}

// A reset status read refused with a Retry-After carries the wait, in seconds
// or as an HTTP date, with its status; a missing, malformed or passed value
// carries none.
func TestFetchLimitResetStatusCarriesRetryAfter(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		header string
		want   time.Duration
		hinted bool
	}{
		{"120", 2 * time.Minute, true},
		{now.Add(10 * time.Minute).UTC().Format(http.TimeFormat), 10 * time.Minute, true},
		{"", 0, false},
		{"soon", 0, false},
		{"0", 0, false},
		{"-5", 0, false},
		{now.Add(-time.Minute).UTC().Format(http.TimeFormat), 0, false},
	} {
		auth := &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp := jsonResponse(req, `{"error":"rate limited"}`)
			resp.StatusCode = http.StatusTooManyRequests
			if tc.header != "" {
				resp.Header.Set("Retry-After", tc.header)
			}
			return resp, nil
		})}}
		_, err := auth.FetchLimitResetStatus(context.Background(), "fixture-only", LimitResetUserAgent("2.1.332"))
		var status interface{ StatusCode() int }
		var hinted interface{ RetryAfter() *time.Duration }
		if !errors.As(err, &status) || status.StatusCode() != http.StatusTooManyRequests || !errors.As(err, &hinted) {
			t.Fatalf("Retry-After %q: err=%v", tc.header, err)
		}
		wait := hinted.RetryAfter()
		if (wait != nil) != tc.hinted {
			t.Fatalf("Retry-After %q: wait=%v, want hinted=%v", tc.header, wait, tc.hinted)
		}
		// An HTTP date has one-second resolution.
		if wait != nil && (*wait > tc.want || *wait < tc.want-2*time.Second) {
			t.Fatalf("Retry-After %q: wait=%s, want %s", tc.header, *wait, tc.want)
		}
	}
}

func TestFetchLimitResetStatusRejectsBodyWithoutUsageWindows(t *testing.T) {
	auth := &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(req, `{"cedar_ember":{"eligible":false,"grants":[]}}`), nil
	})}}
	if _, err := auth.FetchLimitResetStatus(context.Background(), "fixture-only", LimitResetUserAgent("2.1.332")); err == nil {
		t.Fatal("reset-only response accepted without usage windows")
	}
}

type neverAnsweringUsageDialer struct{ t *testing.T }

func (d neverAnsweringUsageDialer) Dial(_, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	// Consume the TLS ClientHello, but never send a ServerHello. Closing the
	// client on handshake cancellation releases the simulated server too.
	go func() {
		defer func() {
			if errClose := server.Close(); errClose != nil {
				d.t.Errorf("close simulated server: %v", errClose)
			}
		}()
		_, _ = io.Copy(io.Discard, server)
	}()
	return client, nil
}

func TestClaudeQuotaStalledHandshakeReleasesNextPollSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := newUtlsRoundTripper(nil)
		transport.dialer = neverAnsweringUsageDialer{t: t}
		t.Cleanup(transport.CloseIdleConnections)
		client := &ClaudeAuth{httpClient: &http.Client{Transport: transport}}
		m := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{RequestRetry: 3}
		cfg.Claude.Quota.Enabled = true
		m.SetConfig(cfg)
		seat, errRegister := m.Register(context.Background(), &coreauth.Auth{ID: "stalled", Provider: "claude", Status: coreauth.StatusActive, Metadata: map[string]any{"access_token": "fixture"}})
		if errRegister != nil {
			t.Fatal(errRegister)
		}
		m.RegisterExecutor(&delayedBodyQuotaPoller{auth: client})
		m.StartQuotaPolling(context.Background())
		t.Cleanup(m.StopQuotaPolling)
		synctest.Wait()
		<-time.After(claudeUsageConnectTimeout + time.Second)
		synctest.Wait()
		first, _ := m.ClaudeQuotaCached(seat.ID)
		if first.Polls != 1 || first.Refreshing || first.PolledAt != nil {
			t.Fatalf("stuck handshake retained first slot: %+v", first)
		}
		<-time.After(time.Minute + 5*time.Second)
		synctest.Wait()
		next, _ := m.ClaudeQuotaCached(seat.ID)
		if next.Polls != 2 || next.Refreshing || next.PolledAt != nil {
			t.Fatalf("next slot not reached after handshake failure: %+v", next)
		}
	})
}

func TestFetchOAuthUsageRetainsHTTPStatusWithoutBody(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{{429, "secret-response"}, {200, "invalid-json-secret"}} {
		auth := &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body)), Request: req}, nil
		})}}
		_, errFetch := auth.FetchOAuthUsage(context.Background(), "test-access")
		var statusError interface{ StatusCode() int }
		if !errors.As(errFetch, &statusError) || statusError.StatusCode() != tc.status || strings.Contains(errFetch.Error(), "secret") {
			t.Fatalf("status not safely retained: %v", errFetch)
		}
	}
}

func TestParseOAuthUsageScopedModel(t *testing.T) {
	// Synthetic fixture built from the round-12 sidecar body-shape report;
	// this is not a captured account response and contains no credentials.
	body, errRead := os.ReadFile("testdata/oauth_usage_scoped_limits.json")
	if errRead != nil {
		t.Fatal(errRead)
	}
	reset := time.Date(2026, 11, 2, 2, 59, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, body string
		want       map[string]OAuthUsageWindow
	}{
		{"documented live shape", string(body), map[string]OAuthUsageWindow{"five_hour": {Utilization: 100, ResetsAt: reset}, "seven_day": {Utilization: 100, ResetsAt: reset}, "Fable": {Utilization: 100, ResetsAt: reset}}},
		{"nested name wins", `{"limits":[{"scope":{"model":{"display_name":" Fable "}},"display_name":"Other","percent":100,"resets_at":"2026-11-02T02:59:00Z"}]}`, map[string]OAuthUsageWindow{"Fable": {Utilization: 100, ResetsAt: reset}}},
		{"missing model is skipped", `{"limits":[{"scope":{},"display_name":" Fable ","percent":0,"resets_at":"2026-11-02T02:59:00Z"}]}`, map[string]OAuthUsageWindow{}},
		{"null model is skipped", `{"limits":[{"scope":{"model":null},"display_name":"Fable","percent":0,"resets_at":"2026-11-02T02:59:00Z"}]}`, map[string]OAuthUsageWindow{}},
		{"null scope is skipped", `{"limits":[{"scope":null,"display_name":"Fable","percent":100,"resets_at":"2026-11-02T02:59:00Z"}]}`, map[string]OAuthUsageWindow{}},
		{"unnamed model is skipped", `{"limits":[{"scope":{"model":{}},"display_name":"Fable","percent":100,"resets_at":"2026-11-02T02:59:00Z"}]}`, map[string]OAuthUsageWindow{}},
		{"blank model name is skipped", `{"limits":[{"scope":{"model":{"display_name":" "}},"display_name":"Fable","percent":100,"resets_at":"2026-11-02T02:59:00Z"}]}`, map[string]OAuthUsageWindow{}},
		{"utilization fallback", `{"limits":[{"scope":{"model":{"display_name":"Fable"}},"utilization":99.5,"resets_at":"2026-11-02T02:59:00Z"}]}`, map[string]OAuthUsageWindow{"Fable": {Utilization: 99.5, ResetsAt: reset}}},
		{"top-level name with utilization is skipped", `{"limits":[{"display_name":"Fable","utilization":99.5,"resets_at":"2026-11-02T02:59:00Z"}]}`, map[string]OAuthUsageWindow{}},
		{"zero percent wins over utilization", `{"limits":[{"scope":{"model":{"display_name":"Fable"}},"percent":0,"utilization":100,"resets_at":"2026-11-02T02:59:00Z"}]}`, map[string]OAuthUsageWindow{"Fable": {ResetsAt: reset}}},
		{"nested reserved name", `{"limits":[{"scope":{"model":{"display_name":" five_hour "}},"percent":100,"resets_at":"2026-11-02T02:59:00Z"}]}`, map[string]OAuthUsageWindow{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, errParse := parseOAuthUsage([]byte(tc.body))
			if errParse != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("windows=%v err=%v, want %v", got, errParse, tc.want)
			}
		})
	}
}

type delayedUsageBody struct {
	io.Reader
	release <-chan struct{}
}

func (b *delayedUsageBody) Read(p []byte) (int, error) {
	<-b.release
	return b.Reader.Read(p)
}

func TestClaudeQuotaUsageCapturesReceiptBeforeBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bodyReady := make(chan struct{})
		done := make(chan struct{})
		receipt := time.Now()
		auth := &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp := jsonResponse(req, "")
			resp.Body = io.NopCloser(&delayedUsageBody{
				Reader:  strings.NewReader(`{"limits":[{"scope":{"model":{"display_name":"Fable"}},"percent":0,"resets_at":"2026-11-02T02:59:00Z"}]}`),
				release: bodyReady,
			})
			return resp, nil
		})}}
		var windows map[string]OAuthUsageWindow
		var errFetch error
		go func() {
			windows, errFetch = auth.FetchOAuthUsage(context.Background(), "test-access")
			close(done)
		}()
		synctest.Wait()
		<-time.After(2 * time.Second)
		close(bodyReady)
		<-done
		if errFetch != nil {
			t.Fatal(errFetch)
		}
		if got := windows["Fable"].ObservedAt; !got.Equal(receipt) {
			t.Fatalf("usage receipt=%v, want headers at %v, completion at %v", got, receipt, time.Now())
		}
	})
}

type delayedBodyQuotaPoller struct {
	coreauth.ProviderExecutor
	auth *ClaudeAuth
}

func (*delayedBodyQuotaPoller) Identifier() string { return "claude" }

func (p *delayedBodyQuotaPoller) PollQuota(ctx context.Context, _ *coreauth.Auth) (map[string]coreauth.QuotaWindow, error) {
	windows, errFetch := p.auth.FetchOAuthUsage(ctx, "test-access")
	result := make(map[string]coreauth.QuotaWindow, len(windows))
	for name, window := range windows {
		result[name] = coreauth.QuotaWindow{Utilization: window.Utilization, ResetsAt: window.ResetsAt, ObservedAt: window.ObservedAt}
	}
	return result, errFetch
}

func TestClaudeQuotaDelayedUsageBodyCannotReleaseHeaderHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bodyReady := make(chan struct{})
		usage := &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp := jsonResponse(req, "")
			resp.Body = io.NopCloser(&delayedUsageBody{
				Reader:  strings.NewReader(`{"limits":[{"scope":{"model":{"display_name":"Fable"}},"percent":0,"resets_at":"2026-11-02T02:59:00Z"}]}`),
				release: bodyReady,
			})
			return resp, nil
		})}}
		m := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{RequestRetry: 3}
		cfg.Claude.Quota.Enabled = true
		m.SetConfig(cfg)
		id := t.Name()
		if _, errRegister := m.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "claude", Status: coreauth.StatusActive, Metadata: map[string]any{"access_token": "test-access"}}); errRegister != nil {
			t.Fatal(errRegister)
		}
		m.RegisterExecutor(&delayedBodyQuotaPoller{auth: usage})
		m.StartQuotaPolling(context.Background())
		t.Cleanup(m.StopQuotaPolling)
		synctest.Wait() // T0: usage response headers received, body blocked.
		<-time.After(time.Second)
		ctx := internallogging.WithFreshResponseHeadersHolder(context.Background())
		internallogging.SetResponseHeaders(ctx, http.Header{
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": {"1.0"},
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":       {"2026-11-02T02:59:00Z"},
		})
		m.MarkResult(ctx, coreauth.Result{AuthID: id, Provider: "claude", Model: "claude-fable-5-1", Success: true}) // T1.
		<-time.After(time.Second)
		close(bodyReady) // T2: the older usage body completes.
		synctest.Wait()
		auth, _ := m.GetByID(id)
		state := auth.ModelStates["claude-fable-5-1"]
		if auth.Quota.Windows["Fable"].Utilization != 100 || state == nil || !state.Unavailable || state.Quota.Reason != "quota_cap" || !state.NextRetryAfter.After(time.Now()) {
			t.Fatalf("delayed usage body cleared the newer header hold: window=%+v state=%+v", auth.Quota.Windows["Fable"], state)
		}
	})
}
