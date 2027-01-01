package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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
		{name: "read timeout negative", args: []string{"-read-timeout", "-1s"}, wantErrFor: "-read-timeout"},
		{name: "write timeout negative", args: []string{"-write-timeout", "-1s"}, wantErrFor: "-write-timeout"},
		{name: "idle timeout negative", args: []string{"-idle-timeout", "-1s"}, wantErrFor: "-idle-timeout"},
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
		"-read-timeout", "0",
		"-write-timeout", "7s",
		"-idle-timeout", "9s",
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
		ReadTimeout:       0,
		WriteTimeout:      7 * time.Second,
		IdleTimeout:       9 * time.Second,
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

// A flushed response does not renew net/http's write deadline.
func TestStreamingWriteTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		want    string
		wantErr bool
	}{
		{"deadline truncates", 100 * time.Millisecond, "first\n", true},
		{"disabled completes", 0, "first\nsecond\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "first\n")
				w.(http.Flusher).Flush()
				time.Sleep(300 * time.Millisecond)
				_, _ = io.WriteString(w, "second\n")
			})
			server := httptest.NewUnstartedServer(handler)
			server.Config = newHTTPServer("", handler, serverTimeouts{Write: tc.timeout})
			server.Start()
			defer server.Close()
			client := server.Client()
			client.Timeout = 3 * time.Second
			res, err := client.Get(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if string(body) != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("body = %q, error = %v; want %q, error=%v", body, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestHTTPServerTimeoutDefaults(t *testing.T) {
	cfg, err := parseFlags(nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := newHTTPServer(":8080", http.NotFoundHandler(), serverTimeouts{Read: cfg.ReadTimeout, Write: cfg.WriteTimeout, Idle: cfg.IdleTimeout})
	if srv.ReadTimeout != 30*time.Second || srv.WriteTimeout != 30*time.Second || srv.IdleTimeout != 60*time.Second || srv.ReadHeaderTimeout != 10*time.Second {
		t.Fatalf("unexpected defaults: read=%v write=%v idle=%v header=%v", srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout, srv.ReadHeaderTimeout)
	}
	cfg, err = parseFlags([]string{"-read-timeout=0", "-write-timeout=0", "-idle-timeout=0"})
	if err != nil {
		t.Fatal(err)
	}
	srv = newHTTPServer(":8080", http.NotFoundHandler(), serverTimeouts{Read: cfg.ReadTimeout, Write: cfg.WriteTimeout, Idle: cfg.IdleTimeout})
	if srv.ReadTimeout != 0 || srv.WriteTimeout != 0 || srv.IdleTimeout != 0 || srv.ReadHeaderTimeout != 10*time.Second {
		t.Fatalf("unexpected zero timeouts: read=%v write=%v idle=%v header=%v", srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout, srv.ReadHeaderTimeout)
	}
}

func TestStreamingEventsWithWriteTimeoutDisabled(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 10; i++ {
			_, _ = io.WriteString(w, "data: event\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
	})
	server := httptest.NewUnstartedServer(handler)
	server.Config = newHTTPServer("", handler, serverTimeouts{})
	server.Start()
	defer server.Close()
	client := server.Client()
	client.Timeout = 3 * time.Second
	res, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || string(body) != strings.Repeat("data: event\n\n", 10) {
		t.Fatalf("stream = %q, error = %v", body, err)
	}
}

func TestParseFlagsConfigFile(t *testing.T) {
	writeTempConfig := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write temp config: %v", err)
		}
		return path
	}

	t.Run("precedence flag beats file beats default", func(t *testing.T) {
		cfgPath := writeTempConfig(t, `{
			"port": "8085",
			"admin_port": "9095",
			"backend": "http://file-backend:8081",
			"rate_limit": 250,
			"max_rate_limit_ips": 1200,
			"cache_ttl": "10m",
			"max_cache_entries": 500,
			"max_cache_body_bytes": 4096,
			"trust_proxy": true,
			"upstream_timeout": "12s",
			"read_timeout": "15s",
			"write_timeout": "0",
			"idle_timeout": "45s",
			"log_format": "text"
		}`)

		tests := []struct {
			name string
			args []string
			want *Config
		}{
			{
				name: "file values override defaults",
				args: []string{"-config", cfgPath},
				want: &Config{
					Port:              "8085",
					AdminPort:         "9095",
					BackendURL:        "http://file-backend:8081",
					RateLimitPerMin:   250,
					MaxRateLimitIPs:   1200,
					CacheTTL:          10 * time.Minute,
					MaxCacheEntries:   500,
					MaxCacheBodyBytes: 4096,
					TrustProxyHeaders: true,
					UpstreamTimeout:   12 * time.Second,
					ReadTimeout:       15 * time.Second,
					WriteTimeout:      0,
					IdleTimeout:       45 * time.Second,
					LogFormat:         "text",
				},
			},
			{
				name: "cli flags override file values",
				args: []string{
					"-config", cfgPath,
					"-port", "8089",
					"-rate-limit", "50",
					"-cache-ttl", "90s",
					"-trust-proxy=false",
					"-read-timeout", "0",
					"-write-timeout", "20s",
					"-idle-timeout", "90s",
					"-log-format", "json",
				},
				want: &Config{
					Port:              "8089",
					AdminPort:         "9095",
					BackendURL:        "http://file-backend:8081",
					RateLimitPerMin:   50,
					MaxRateLimitIPs:   1200,
					CacheTTL:          90 * time.Second,
					MaxCacheEntries:   500,
					MaxCacheBodyBytes: 4096,
					TrustProxyHeaders: false,
					UpstreamTimeout:   12 * time.Second,
					ReadTimeout:       0,
					WriteTimeout:      20 * time.Second,
					IdleTimeout:       90 * time.Second,
					LogFormat:         "json",
				},
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				got, err := parseFlags(tc.args)
				if err != nil {
					t.Fatalf("parseFlags() error = %v", err)
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("parseFlags() = %#v, want %#v", got, tc.want)
				}
			})
		}
	})

	t.Run("partial file preserves defaults", func(t *testing.T) {
		cfgPath := writeTempConfig(t, `{"port": "8090", "rate_limit": 42}`)
		got, err := parseFlags([]string{"-config", cfgPath})
		if err != nil {
			t.Fatalf("parseFlags() error = %v", err)
		}
		if got.Port != "8090" || got.RateLimitPerMin != 42 {
			t.Fatalf("expected file overrides applied, got %#v", got)
		}
		if got.BackendURL != "http://localhost:8081" || got.CacheTTL != 5*time.Minute || got.ReadTimeout != 30*time.Second || got.WriteTimeout != 30*time.Second || got.IdleTimeout != 60*time.Second || got.LogFormat != "json" {
			t.Fatalf("expected omitted keys to keep defaults, got %#v", got)
		}
	})

	t.Run("errors", func(t *testing.T) {
		tests := []struct {
			name       string
			content    string
			args       []string
			wantErrSub string
		}{
			{
				name:       "unknown key rejected",
				content:    `{"port": "8080", "burst_size": 10}`,
				wantErrSub: "unknown field",
			},
			{
				name:       "invalid json rejected",
				content:    `{"port":`,
				wantErrSub: "parse -config",
			},
			{
				name:       "trailing data rejected",
				content:    `{"port": "8080"} {"extra": 1}`,
				wantErrSub: "unexpected trailing data",
			},
			{
				name:       "invalid cache_ttl duration",
				content:    `{"cache_ttl": "not-a-duration"}`,
				wantErrSub: "cache_ttl",
			},
			{
				name:       "invalid upstream_timeout duration",
				content:    `{"upstream_timeout": "forever"}`,
				wantErrSub: "upstream_timeout",
			},
			{
				name:       "invalid read_timeout duration",
				content:    `{"read_timeout": "bad"}`,
				wantErrSub: "read_timeout",
			},
			{
				name:       "invalid write_timeout duration",
				content:    `{"write_timeout": "bad"}`,
				wantErrSub: "write_timeout",
			},
			{
				name:       "invalid idle_timeout duration",
				content:    `{"idle_timeout": "bad"}`,
				wantErrSub: "idle_timeout",
			},
			{
				name:       "negative write_timeout in file",
				content:    `{"write_timeout": "-1s"}`,
				wantErrSub: "-write-timeout",
			},
			{
				name:       "invalid rate_limit in file",
				content:    `{"rate_limit": 0}`,
				wantErrSub: "-rate-limit",
			},
			{
				name:       "equal port and admin_port in file",
				content:    `{"port": "8080", "admin_port": "8080"}`,
				wantErrSub: "-admin-port",
			},
			{
				name:       "missing file rejected",
				args:       []string{"-config", filepath.Join(t.TempDir(), "does-not-exist.json")},
				wantErrSub: "open -config",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				args := tc.args
				if args == nil {
					args = []string{"-config", writeTempConfig(t, tc.content)}
				}
				_, err := parseFlags(args)
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("parseFlags() error = %v, want error containing %q", err, tc.wantErrSub)
				}
			})
		}
	})
}

func TestExampleConfigFile(t *testing.T) {
	// The example config lives at the repository root, one level above this package.
	example := filepath.Join("..", "..", "example_config.json")
	got, err := parseFlags([]string{"-config", example})
	if err != nil {
		t.Fatalf("parseFlags(-config example_config.json) error = %v", err)
	}
	defaults, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags(nil) error = %v", err)
	}
	if !reflect.DeepEqual(got, defaults) {
		t.Fatalf("example_config.json config = %#v, want defaults %#v", got, defaults)
	}
}
