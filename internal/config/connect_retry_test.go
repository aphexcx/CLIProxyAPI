package config

import (
	"testing"
	"time"
)

func TestEffectiveConnectRetry(t *testing.T) {
	defaults := ConnectRetryPolicy{Tries: 3, Pause: 500 * time.Millisecond, WaitMax: 8 * time.Second}
	for _, tt := range []struct {
		name string
		yaml string
		want ConnectRetryPolicy
	}{
		{name: "none of the three named", yaml: "config-version: 8\nserver: {port: 8317}\n", want: defaults},
		{name: "all three named", yaml: "config-version: 8\nrouting: {retry: {connect-tries: 1, connect-pause-ms: 20, connect-wait-max-ms: 300}}\n",
			want: ConnectRetryPolicy{Tries: 1, Pause: 20 * time.Millisecond, WaitMax: 300 * time.Millisecond}},
		{name: "one named keeps the other defaults", yaml: "config-version: 8\nrouting: {retry: {connect-tries: 5}}\n",
			want: ConnectRetryPolicy{Tries: 5, Pause: 500 * time.Millisecond, WaitMax: 8 * time.Second}},
		{name: "zero tries", yaml: "config-version: 8\nrouting: {retry: {connect-tries: 0}}\n", want: ConnectRetryPolicy{}},
		{name: "zero pause", yaml: "config-version: 8\nrouting: {retry: {connect-pause-ms: 0}}\n", want: ConnectRetryPolicy{}},
		{name: "zero longest wait", yaml: "config-version: 8\nrouting: {retry: {connect-wait-max-ms: 0}}\n", want: ConnectRetryPolicy{}},
		{name: "negative tries", yaml: "config-version: 8\nrouting: {retry: {connect-tries: -1}}\n", want: ConnectRetryPolicy{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, errParse := ParseConfigBytes([]byte(tt.yaml))
			if errParse != nil {
				t.Fatal(errParse)
			}
			if got := cfg.EffectiveConnectRetry(); got != tt.want {
				t.Fatalf("EffectiveConnectRetry() = %+v, want %+v", got, tt.want)
			}
			if got := cfg.CloneForRuntime().EffectiveConnectRetry(); got != tt.want {
				t.Fatalf("runtime clone: EffectiveConnectRetry() = %+v, want %+v", got, tt.want)
			}
		})
	}
	if got := (*Config)(nil).EffectiveConnectRetry(); got != defaults {
		t.Fatalf("nil config: EffectiveConnectRetry() = %+v, want %+v", got, defaults)
	}
}
