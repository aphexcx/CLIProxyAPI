package claude

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// OAuthUsageWindow is one account or named model window from the usage endpoint.
type OAuthUsageWindow struct {
	Utilization float64
	ResetsAt    time.Time
	ObservedAt  time.Time // Response header receipt; zero for a body parsed in isolation.
}

// controlPlaneHTTPError exposes an HTTP status without leaking response bodies.
type controlPlaneHTTPError struct {
	status int
	err    error
	// retryAfter is the answer's Retry-After, when it carried a usable one.
	retryAfter *time.Duration
}

func (e *controlPlaneHTTPError) Error() string   { return e.err.Error() }
func (e *controlPlaneHTTPError) Unwrap() error   { return e.err }
func (e *controlPlaneHTTPError) StatusCode() int { return e.status }

// RetryAfter is the wait the answer asked for, or nil when it named none.
func (e *controlPlaneHTTPError) RetryAfter() *time.Duration {
	if e.retryAfter == nil {
		return nil
	}
	wait := *e.retryAfter
	return &wait
}

// controlPlaneRetryAfter reads a Retry-After header in seconds or as an HTTP
// date. A missing, malformed or already passed value names no wait.
func controlPlaneRetryAfter(header http.Header, now time.Time) *time.Duration {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if raw == "" {
		return nil
	}
	var wait time.Duration
	if seconds, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil {
		if seconds <= 0 || seconds > int64(math.MaxInt64/int64(time.Second)) {
			return nil
		}
		wait = time.Duration(seconds) * time.Second
	} else if at, errDate := http.ParseTime(raw); errDate == nil {
		wait = at.Sub(now)
	}
	if wait <= 0 {
		return nil
	}
	return &wait
}

func parseOAuthUsage(body []byte) (map[string]OAuthUsageWindow, error) {
	type usageWindow struct {
		Utilization *float64 `json:"utilization"`
		Percent     *float64 `json:"percent"`
		ResetsAt    string   `json:"resets_at"`
		Scope       struct {
			Model *struct {
				DisplayName string `json:"display_name"`
			} `json:"model"`
		} `json:"scope"`
	}
	var payload struct {
		FiveHour *usageWindow  `json:"five_hour"`
		SevenDay *usageWindow  `json:"seven_day"`
		Limits   []usageWindow `json:"limits"`
	}
	if errDecode := json.Unmarshal(body, &payload); errDecode != nil || strings.TrimSpace(string(body)) == "null" {
		return nil, fmt.Errorf("parse Claude OAuth usage: invalid response")
	}
	windows := make(map[string]OAuthUsageWindow)
	invalidWindow := false
	add := func(name string, window *usageWindow, percent *float64) {
		if window == nil {
			return
		}
		if percent == nil || math.IsNaN(*percent) || math.IsInf(*percent, 0) || *percent < 0 {
			invalidWindow = true
			return
		}
		reset, errParse := time.Parse(time.RFC3339Nano, window.ResetsAt)
		if errParse != nil && window.ResetsAt != "" {
			invalidWindow = true
			return
		}
		windows[name] = OAuthUsageWindow{Utilization: *percent, ResetsAt: reset}
	}
	if payload.FiveHour != nil {
		add("five_hour", payload.FiveHour, payload.FiveHour.Utilization)
	}
	if payload.SevenDay != nil {
		add("seven_day", payload.SevenDay, payload.SevenDay.Utilization)
	}
	for _, window := range payload.Limits {
		if window.Scope.Model == nil {
			continue
		}
		name := strings.TrimSpace(window.Scope.Model.DisplayName)
		if name == "" || name == "five_hour" || name == "seven_day" {
			continue
		}
		percent := window.Percent
		if percent == nil {
			percent = window.Utilization
		}
		add(name, &window, percent)
	}
	if invalidWindow {
		return nil, fmt.Errorf("parse Claude OAuth usage: invalid window")
	}
	return windows, nil
}
