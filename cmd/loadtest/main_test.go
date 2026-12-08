package main

import (
	"testing"
	"time"
)

func TestPercentileUsesNearestRank(t *testing.T) {
	values := []time.Duration{
		1 * time.Millisecond,
		2 * time.Millisecond,
		3 * time.Millisecond,
		4 * time.Millisecond,
		5 * time.Millisecond,
	}

	if got := percentile(values, 0.50); got != 3 {
		t.Fatalf("P50 = %.2fms, want 3ms", got)
	}
	if got := percentile(values, 0.95); got != 5 {
		t.Fatalf("P95 = %.2fms, want 5ms", got)
	}
	if got := percentile(values, 0.99); got != 5 {
		t.Fatalf("P99 = %.2fms, want 5ms", got)
	}
}

func TestPercentileEmptyInputIsZero(t *testing.T) {
	if got := percentile(nil, 0.95); got != 0 {
		t.Fatalf("percentile(nil) = %.2f, want 0", got)
	}
}

func TestValidateConfigRejectsInvalidBounds(t *testing.T) {
	base := config{
		baseURL:     "http://127.0.0.1:8080",
		duration:    time.Second,
		concurrency: 4,
		amount:      49900,
		currency:    "INR",
		timeout:     5 * time.Second,
	}

	cases := []struct {
		name string
		edit func(*config)
	}{
		{"zero duration", func(c *config) { c.duration = 0 }},
		{"zero concurrency", func(c *config) { c.concurrency = 0 }},
		{"excessive concurrency", func(c *config) { c.concurrency = 501 }},
		{"non-positive amount", func(c *config) { c.amount = 0 }},
		{"invalid currency", func(c *config) { c.currency = "US" }},
		{"zero timeout", func(c *config) { c.timeout = 0 }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.edit(&cfg)
			if err := validateConfig(cfg); err == nil {
				t.Fatal("validateConfig() expected an error")
			}
		})
	}
}
