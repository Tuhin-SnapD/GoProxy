package main

import (
	"bytes"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseFlagsValidation(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantErrFor string
	}{
		{name: "rate limit zero", args: []string{"-rate-limit", "0"}, wantErrFor: "-rate-limit"},
		{name: "rate limit negative", args: []string{"-rate-limit", "-5"}, wantErrFor: "-rate-limit"},
		{name: "max rate limit IPs zero", args: []string{"-max-rate-limit-ips", "0"}, wantErrFor: "-max-rate-limit-ips"},
		{name: "max rate limit IPs negative", args: []string{"-max-rate-limit-ips", "-1"}, wantErrFor: "-max-rate-limit-ips"},
		{name: "minimum rate limit IP cap", args: []string{"-max-rate-limit-ips", "1"}},
		{name: "cache ttl zero", args: []string{"-cache-ttl", "0s"}, wantErrFor: "-cache-ttl"},
		{name: "cache ttl negative", args: []string{"-cache-ttl", "-1s"}, wantErrFor: "-cache-ttl"},
		{name: "max cache entries zero", args: []string{"-max-cache-entries", "0"}, wantErrFor: "-max-cache-entries"},
		{name: "max cache entries negative", args: []string{"-max-cache-entries", "-1"}, wantErrFor: "-max-cache-entries"},
		{name: "max cache body bytes zero", args: []string{"-max-cache-body-bytes", "0"}, wantErrFor: "-max-cache-body-bytes"},
		{name: "max cache body bytes negative", args: []string{"-max-cache-body-bytes", "-1"}, wantErrFor: "-max-cache-body-bytes"},
		{name: "upstream timeout zero", args: []string{"-upstream-timeout", "0s"}, wantErrFor: "-upstream-timeout"},
		{name: "upstream timeout negative", args: []string{"-upstream-timeout", "-1s"}, wantErrFor: "-upstream-timeout"},
		{name: "port non-numeric", args: []string{"-port", "http"}, wantErrFor: "-port"},
		{name: "port below range", args: []string{"-port", "0"}, wantErrFor: "-port"},
		{name: "port above range", args: []string{"-port", "65536"}, wantErrFor: "-port"},
		{name: "admin port non-numeric", args: []string{"-admin-port", "http"}, wantErrFor: "-admin-port"},
		{name: "admin port below range", args: []string{"-admin-port", "0"}, wantErrFor: "-admin-port"},
		{name: "admin port above range", args: []string{"-admin-port", "65536"}, wantErrFor: "-admin-port"},
		{name: "ports equal", args: []string{"-port", "8080", "-admin-port", "8080"}, wantErrFor: "-admin-port"},
		{name: "ports equal with leading zero", args: []string{"-port", "8080", "-admin-port", "08080"}, wantErrFor: "-admin-port"},
		{name: "valid minimum port", args: []string{"-port", "1"}},
		{name: "valid maximum ports", args: []string{"-port", "65535", "-admin-port", "65534"}},
		{name: "optional admin port omitted", args: nil},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseFlags(test.args)
			if test.wantErrFor == "" {
				if err != nil {
					t.Fatalf("parseFlags() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErrFor) {
				t.Fatalf("parseFlags() error = %v, want error containing %q", err, test.wantErrFor)
			}
		})
	}
}

func TestParseFlagsConfig(t *testing.T) {
	config, err := parseFlags([]string{
		"-port", "8081",
		"-admin-port", "9091",
		"-backend", "https://backend.example.test/api",
		"-rate-limit", "7",
		"-max-rate-limit-ips", "3",
		"-cache-ttl", "2m",
		"-max-cache-entries", "42",
		"-max-cache-body-bytes", "2048",
		"-trust-proxy=true",
		"-upstream-timeout", "3s",
		"-log-format", "text",
	})
	if err != nil {
		t.Fatalf("parseFlags() error = %v", err)
	}

	want := &Config{
		Port:              "8081",
		AdminPort:         "9091",
		BackendURL:        "https://backend.example.test/api",
		RateLimitPerMin:   7,
		MaxRateLimitIPs:   3,
		CacheTTL:          2 * time.Minute,
		MaxCacheEntries:   42,
		MaxCacheBodyBytes: 2048,
		TrustProxyHeaders: true,
		UpstreamTimeout:   3 * time.Second,
		LogFormat:         "text",
	}
	if !reflect.DeepEqual(config, want) {
		t.Fatalf("parseFlags() config = %#v, want %#v", config, want)
	}
}

func TestFlagExitCode(t *testing.T) {
	if len(os.Args) == 4 && os.Args[2] == "--" {
		switch os.Args[3] {
		case "--help", "--unknown-flag":
			os.Args = []string{os.Args[0], os.Args[3]}
			main()
			return
		default:
			t.Fatal("unexpected test argument")
		}
	}

	for _, tt := range []struct {
		arg      string
		wantCode int
		wantText string
	}{
		{"--help", 0, "Usage of goproxy:"},
		{"--unknown-flag", 2, "flag provided but not defined: -unknown-flag"},
	} {
		t.Run(tt.arg, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestFlagExitCode$", "--", tt.arg)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			err := cmd.Run()
			if cmd.ProcessState == nil {
				t.Fatal(err)
			}
			out := stderr.String()
			if got := cmd.ProcessState.ExitCode(); got != tt.wantCode || !strings.HasPrefix(out, tt.wantText+"\n") || strings.Contains(out, "flag: help requested") {
				t.Fatalf("%s: exit %d, want %d and %q, got %s", tt.arg, got, tt.wantCode, tt.wantText, out)
			}
		})
	}
}
