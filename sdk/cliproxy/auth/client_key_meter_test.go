package auth

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const meterModel = "claude-meter-model"

func newMeterHub(t *testing.T, cfg *config.Config) *Manager {
	t.Helper()
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	m.SetConfig(cfg)
	if _, errRegister := m.Register(context.Background(), &Auth{ID: "meter-outside", Provider: "claude", Status: StatusActive,
		Attributes: map[string]string{"api_key": "upstream-key", CredentialGroupAttribute: "outside-a"}}); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient("meter-outside", "claude", []*registry.ModelInfo{{ID: meterModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("meter-outside") })
	return m
}

func meterRecord(key string, at time.Time, input, output int64) usage.Record {
	return usage.Record{APIKey: key, AuthID: "meter-outside", Model: meterModel, RequestedAt: at,
		Detail: usage.Detail{InputTokens: input, OutputTokens: output, CacheReadTokens: 20, CacheCreationTokens: 10}}
}

func reportRow(t *testing.T, m *Manager, label string) ClientKeyUsageRow {
	t.Helper()
	for _, row := range m.ClientKeyUsageReport(time.Now()).Rows {
		if row.Label == label {
			return row
		}
	}
	t.Fatalf("no usage row for %s in %+v", label, m.ClientKeyUsageReport(time.Now()))
	return ClientKeyUsageRow{}
}

func TestClientKeyMeterKeepsTheMonthAcrossARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml.client-key-usage")
	cfg := &config.Config{}
	cfg.APIKeyPolicies = map[string]config.APIKeyPolicy{"box-key-restart": {Label: "box-restart",
		MonthlyCaps: map[string]config.MonthlyCap{"outside-a": {Tokens: 500}}}}
	first := newMeterHub(t, cfg)
	first.StartClientKeyMeter(context.Background(), path)
	plugin := first.ClientKeyMeterPlugin()
	for i := 0; i < 3; i++ {
		plugin.HandleUsage(context.Background(), meterRecord("box-key-restart", time.Now(), 100, 50))
	}
	first.StopClientKeyMeter()
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("the meter left no file: %v", errRead)
	}
	if strings.Contains(string(data), "box-key-restart") {
		t.Fatal("the meter file holds the client key in clear")
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("meter file mode = %v, want 0600", info.Mode().Perm())
	}

	second := newMeterHub(t, cfg)
	second.StartClientKeyMeter(context.Background(), path)
	t.Cleanup(second.StopClientKeyMeter)
	row := reportRow(t, second, "box-restart")
	if row.Requests != 3 || row.Tokens() != 3*180 || row.Group != "outside-a" || row.Model != meterModel {
		t.Fatalf("after the restart the month reads %+v, want 3 requests and 540 tokens on outside-a", row)
	}
	// The restarted hub enforces the cap on the month it read back.
	second.RegisterExecutor(&mockCustomErrorExecutor{identifier: "claude",
		executeFn: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			t.Fatal("a key past its cap reached the capped group")
			return cliproxyexecutor.Response{}, nil
		}})
	ctx := usage.WithAPIKey(context.Background(), "box-key-restart")
	_, errExecute := second.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: meterModel, Payload: []byte(`{}`)}, cliproxyexecutor.Options{})
	var capErr *ClientKeyCapError
	if !errors.As(errExecute, &capErr) || capErr.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("past the cap after a restart: %v, want 429 monthly cap reached", errExecute)
	}
	if !strings.HasPrefix(errExecute.Error(), "monthly cap reached; resets at ") {
		t.Fatalf("cap body = %q", errExecute.Error())
	}
}

func TestClientKeyUsageReadShowsTheEightyPercentMark(t *testing.T) {
	previousHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	hook := logtest.NewGlobal()
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(previousHooks) })
	cfg := &config.Config{}
	cfg.APIKeyPolicies = map[string]config.APIKeyPolicy{"box-key-eighty": {Label: "box-eighty",
		MonthlyCaps: map[string]config.MonthlyCap{"outside-a": {Tokens: 1000}}}}
	m := newMeterHub(t, cfg)
	plugin := m.ClientKeyMeterPlugin()
	// 780 tokens: under the mark.
	plugin.HandleUsage(context.Background(), meterRecord("box-key-eighty", time.Now(), 700, 50))
	if row := reportRow(t, m, "box-eighty"); row.Warn || row.CapTokens != 1000 || row.ShareUsed != 0.78 {
		t.Fatalf("at 78 percent: %+v, want no warn mark", row)
	}
	// 30 more: 810 of 1000.
	plugin.HandleUsage(context.Background(), meterRecord("box-key-eighty", time.Now(), 0, 0))
	row := reportRow(t, m, "box-eighty")
	if !row.Warn || row.CapReached || row.ShareUsed < 0.8 {
		t.Fatalf("at 81 percent: %+v, want the warn mark and no cap", row)
	}
	plugin.HandleUsage(context.Background(), meterRecord("box-key-eighty", time.Now(), 0, 0))
	var warnings []*log.Entry
	for _, entry := range hook.AllEntries() {
		if entry.Message == "client key passed 80 percent of its monthly cap" {
			warnings = append(warnings, entry)
		}
	}
	if len(warnings) != 1 || warnings[0].Level != log.WarnLevel || warnings[0].Data["client_key"] != "box-eighty" {
		t.Fatalf("want one warn line naming the key by its label, got %+v", warnings)
	}
	if report := m.ClientKeyUsageReport(time.Now()); report.WarnShare != 0.8 || report.Month != time.Now().UTC().Format("2006-01") {
		t.Fatalf("report header = %+v", report)
	}
	for _, entry := range hook.AllEntries() {
		if text, _ := entry.String(); strings.Contains(text, "box-key-eighty") {
			t.Fatalf("a log line holds the client key in clear: %s", text)
		}
	}
}

func TestClientKeyWithoutPolicyKeepsEveryGroupAndHasNoCap(t *testing.T) {
	m := newMeterHub(t, &config.Config{})
	ctx := usage.WithAPIKey(context.Background(), "key-without-policy")
	if gated := m.withClientKeyGate(ctx, nil, meterModel); clientKeyGateFromContext(gated) != nil {
		t.Fatal("a key without a policy got a gate; it must keep today's behavior")
	}
	m.ClientKeyMeterPlugin().HandleUsage(context.Background(), meterRecord("key-without-policy", time.Now(), 10, 10))
	rows := m.ClientKeyUsageReport(time.Now()).Rows
	if len(rows) != 1 || rows[0].CapTokens != 0 || rows[0].Warn || rows[0].Label != "" || len(rows[0].KeyID) != 12 {
		t.Fatalf("rows = %+v, want one uncapped row named by a short hash", rows)
	}
}

// BenchmarkClientKeyMeterSaveOfABusyMonth measures one save of a month with 40
// keys, 3 groups, 4 models and 31 days (14,880 rows); the meter saves at most
// once a second, and only after a change.
func BenchmarkClientKeyMeterSaveOfABusyMonth(b *testing.B) {
	path := filepath.Join(b.TempDir(), "config.yaml.client-key-usage")
	meter := &clientKeyMeter{path: path}
	fillBusyMonth(meter)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		meter.mu.Lock()
		meter.dirty = true
		meter.mu.Unlock()
		meter.save()
	}
	b.StopTimer()
	if info, errStat := os.Stat(path); errStat == nil {
		b.ReportMetric(float64(info.Size()), "file-bytes")
	}
}

// fillBusyMonth fills a meter with 40 keys, 3 groups, 4 models and 31 days: 14,880 rows.
func fillBusyMonth(meter *clientKeyMeter) {
	month := time.Now().UTC().Format("2006-01")
	for key := 0; key < 40; key++ {
		for _, group := range []string{"outside-a", "claude-oauth", "central"} {
			for _, model := range []string{"claude-fable-5-2", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"} {
				for day := 1; day <= 31; day++ {
					meter.addLocked(ClientKeyID(string(rune('a'+key))), group, model, month+"-"+twoDigits(day),
						ClientKeyUsage{Requests: 900, InputTokens: 1 << 20, OutputTokens: 1 << 18, CacheReadTokens: 1 << 24, CacheWriteTokens: 1 << 20})
				}
			}
		}
	}
}

func TestClientKeyMeterSavesAndReadsAMonthPastTenThousandRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml.client-key-usage")
	full := &clientKeyMeter{path: path}
	fillBusyMonth(full)
	full.dirty = true
	full.save()
	if full.dirty || full.failing {
		t.Fatal("a month of 14,880 rows was not saved")
	}
	read := &clientKeyMeter{path: path}
	if errLoad := read.load(); errLoad != nil {
		t.Fatal(errLoad)
	}
	if len(read.days) != 14880 {
		t.Fatalf("read back %d rows, want 14,880", len(read.days))
	}
	got := read.monthToDate(ClientKeyID("a"), "central", "claude-opus-5-5", time.Now())
	if got.Requests != 31*900 {
		t.Fatalf("month to date = %+v, want 31 days of 900 requests", got)
	}
}

func twoDigits(n int) string {
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}

// A ledger the meter cannot read is moved aside under a new name and never
// saved over, and the log says where it went.
func TestUnreadableMeterLedgerSurvivesTheNextSaveBesideTheNewOne(t *testing.T) {
	cases := []struct {
		name     string
		contents string
	}{
		{name: "unsupported version", contents: `{"version":99,"rows":[{"key":"k","group":"outside-a","model":"m","day":"2026-12-01","requests":7}]}`},
		{name: "damaged json", contents: `{"version":1,"rows":[{"key":"k","gro`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			previousHooks := log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
			hook := logtest.NewGlobal()
			t.Cleanup(func() { log.StandardLogger().ReplaceHooks(previousHooks) })
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml.client-key-usage")
			if errWrite := os.WriteFile(path, []byte(tc.contents), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}
			m := newMeterHub(t, &config.Config{})
			m.StartClientKeyMeter(context.Background(), path)
			m.ClientKeyMeterPlugin().HandleUsage(context.Background(), meterRecord("box-key-unreadable", time.Now(), 10, 10))
			m.StopClientKeyMeter()

			entries, errList := os.ReadDir(dir)
			if errList != nil {
				t.Fatal(errList)
			}
			var keptAside string
			for _, entry := range entries {
				data, errRead := os.ReadFile(filepath.Join(dir, entry.Name()))
				if errRead == nil && entry.Name() != filepath.Base(path) && string(data) == tc.contents {
					keptAside = entry.Name()
				}
			}
			if keptAside == "" {
				t.Fatalf("the unreadable ledger was not kept beside the new one; the directory holds %v", entries)
			}
			saved, errRead := os.ReadFile(path)
			if errRead != nil || !strings.Contains(string(saved), `"version":1`) {
				t.Fatalf("the new ledger = %q (%v), want this run's usage saved under the usual name", saved, errRead)
			}
			said := false
			for _, entry := range hook.AllEntries() {
				if text, _ := entry.String(); strings.Contains(text, keptAside) && entry.Level <= log.WarnLevel {
					said = true
				}
			}
			if !said {
				t.Fatalf("no warn line names %s, where the unreadable ledger went", keptAside)
			}
		})
	}
}
