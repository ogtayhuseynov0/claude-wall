package main

import "testing"

func TestFractionToUtilization(t *testing.T) {
	cases := []struct {
		rem  float64
		want float64
	}{
		{1.0, 0},
		{0.0, 100},
		{0.75, 25},
		{0.333, 66.7},
		{-0.5, 100},
		{1.5, 0},
	}
	for _, tc := range cases {
		if got := fractionToUtilization(tc.rem); got != tc.want {
			t.Errorf("fractionToUtilization(%v) = %v, want %v", tc.rem, got, tc.want)
		}
	}
}

func TestParseGeminiUsageSummaryAndQuota(t *testing.T) {
	summary := []byte(`{
		"groups": [{
			"displayName": "Claude and GPT models",
			"buckets": [
				{"bucketId": "3p-weekly", "window": "weekly", "remainingFraction": 0.65, "resetTime": "2026-12-16T00:00:00Z"},
				{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 0.90}
			]
		}]
	}`)
	quota := []byte(`{
		"buckets": [
			{"modelId": "gemini-3-flash", "remainingFraction": 0.40, "resetTime": "2026-12-09T20:23:32Z"},
			{"modelId": "gemini-2.5-flash", "remainingFraction": 0.80, "resetTime": "2026-12-09T20:23:32Z"}
		]
	}`)

	u := parseGeminiUsage(summary, quota)
	if u == nil {
		t.Fatal("expected non-nil usageResp")
	}
	// Worst 5h bucket is gemini-3-flash at 60% used (0.40 remaining).
	if u.FiveHour.Utilization != 60 {
		t.Errorf("FiveHour.Utilization = %v, want 60", u.FiveHour.Utilization)
	}
	if u.FiveHour.ResetsAt != "2026-12-09T20:23:32Z" {
		t.Errorf("FiveHour.ResetsAt = %v, want 2026-12-09T20:23:32Z", u.FiveHour.ResetsAt)
	}
	// Weekly bucket from summary is 35% used (0.65 remaining).
	if u.SevenDay.Utilization != 35 {
		t.Errorf("SevenDay.Utilization = %v, want 35", u.SevenDay.Utilization)
	}
	if u.SevenDay.ResetsAt != "2026-12-16T00:00:00Z" {
		t.Errorf("SevenDay.ResetsAt = %v, want 2026-12-16T00:00:00Z", u.SevenDay.ResetsAt)
	}
}

func TestParseGeminiUsageSummaryOnlyFullRemaining(t *testing.T) {
	summary := []byte(`{
		"groups": [{
			"displayName": "Claude and GPT models",
			"buckets": [
				{"bucketId": "3p-weekly", "window": "weekly", "remainingFraction": 1},
				{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 1}
			]
		}]
	}`)
	quota := []byte(`{
		"buckets": [
			{"modelId": "gemini-3-flash", "remainingFraction": 1, "resetTime": "2026-12-09T20:23:32Z"}
		]
	}`)

	u := parseGeminiUsage(summary, quota)
	if u == nil {
		t.Fatal("expected non-nil usageResp")
	}
	if u.FiveHour.Utilization != 0 || u.SevenDay.Utilization != 0 {
		t.Errorf("got 5h=%v wk=%v, want 0/0", u.FiveHour.Utilization, u.SevenDay.Utilization)
	}
	if u.FiveHour.ResetsAt != nil || u.SevenDay.ResetsAt != nil {
		t.Errorf("expected nil resets_at at 0%%, got 5h=%v wk=%v", u.FiveHour.ResetsAt, u.SevenDay.ResetsAt)
	}
}

func TestParseGeminiUsageQuotaFallback(t *testing.T) {
	// Free-tier case where retrieveUserQuotaSummary returns 403 (nil summaryBody).
	quota := []byte(`{
		"buckets": [
			{"modelId": "gemini-3-flash", "remainingFraction": 0.75, "resetTime": "2026-12-09T20:23:32Z"}
		]
	}`)
	u := parseGeminiUsage(nil, quota)
	if u == nil {
		t.Fatal("expected non-nil usageResp")
	}
	if u.FiveHour.Utilization != 25 {
		t.Errorf("FiveHour.Utilization = %v, want 25", u.FiveHour.Utilization)
	}
	if u.FiveHour.ResetsAt != "2026-12-09T20:23:32Z" {
		t.Errorf("FiveHour.ResetsAt = %v, want 2026-12-09T20:23:32Z", u.FiveHour.ResetsAt)
	}
}

func TestParseGeminiUsageEmpty(t *testing.T) {
	if u := parseGeminiUsage(nil, nil); u != nil {
		t.Errorf("expected nil for empty inputs, got %+v", u)
	}
}

func TestParseAgyCLIUsage(t *testing.T) {
	raw := []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
		{"name":"Gemini Models","buckets":[
			{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.989077,"reset_time":"2026-12-16T15:53:36Z"},
			{"id":"gemini-5h","window":"5h","remaining_fraction":0.96757,"reset_time":"2026-12-09T20:53:36Z"}
		]},
		{"name":"Claude and GPT models","buckets":[
			{"id":"3p-weekly","window":"weekly","remaining_fraction":1},
			{"id":"3p-5h","window":"5h","remaining_fraction":1}
		]}
	]}}}`)
	u := parseAgyCLIUsage(raw)
	if u == nil {
		t.Fatal("expected non-nil usageResp")
	}
	if u.FiveHour.Utilization != 3.2 {
		t.Errorf("FiveHour.Utilization = %v, want 3.2", u.FiveHour.Utilization)
	}
	if u.FiveHour.ResetsAt != "2026-12-09T20:53:36Z" {
		t.Errorf("FiveHour.ResetsAt = %v, want 2026-12-09T20:53:36Z", u.FiveHour.ResetsAt)
	}
	if u.SevenDay.Utilization != 1.1 {
		t.Errorf("SevenDay.Utilization = %v, want 1.1", u.SevenDay.Utilization)
	}
	if u.SevenDay.ResetsAt != "2026-12-16T15:53:36Z" {
		t.Errorf("SevenDay.ResetsAt = %v, want 2026-12-16T15:53:36Z", u.SevenDay.ResetsAt)
	}
}
