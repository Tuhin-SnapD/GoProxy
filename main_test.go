package main

import (
	"strings"
	"testing"
)

func TestParseFlagsRejectsInvalidRateLimit(t *testing.T) {
	for _, value := range []string{"0", "-5"} {
		t.Run(value, func(t *testing.T) {
			_, err := parseFlags([]string{"-rate-limit", value})
			if err == nil || !strings.Contains(err.Error(), "-rate-limit") {
				t.Fatalf("parseFlags() error = %v, want -rate-limit validation error", err)
			}
		})
	}
}

func TestParseFlagsAcceptsPositiveRateLimit(t *testing.T) {
	config, err := parseFlags([]string{"-rate-limit", "1"})
	if err != nil {
		t.Fatalf("parseFlags() error = %v", err)
	}
	if config.RateLimitPerMin != 1 {
		t.Fatalf("RateLimitPerMin = %d, want 1", config.RateLimitPerMin)
	}
}
