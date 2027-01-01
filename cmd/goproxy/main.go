package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Tuhin-SnapD/GoProxy/cache"
	"github.com/Tuhin-SnapD/GoProxy/metrics"
	"github.com/Tuhin-SnapD/GoProxy/proxy"
	"github.com/Tuhin-SnapD/GoProxy/ratelimit"
)

type Config struct {
	Port              string
	AdminPort         string
	BackendURL        string
	RateLimitPerMin   int
	MaxRateLimitIPs   int
	CacheTTL          time.Duration
	MaxCacheEntries   int
	MaxCacheBodyBytes int
	TrustProxyHeaders bool
	UpstreamTimeout   time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	LogFormat         string
}

//go:embed ui/*
var embeddedUI embed.FS

func main() {
	config, err := parseFlags(os.Args[1:])
	if err == flag.ErrHelp {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	logger := initLogger(config.LogFormat)
	slog.SetDefault(logger)

	backendParsed, err := url.Parse(config.BackendURL)
	if err != nil || backendParsed.Scheme == "" || backendParsed.Host == "" {
		logger.Error("invalid backend URL", "backend", config.BackendURL)
		os.Exit(1)
	}

	cacheManager := cache.NewWithMaxEntries(config.CacheTTL, config.MaxCacheEntries)
	rateLimiter := ratelimit.NewWithMaxIPs(config.RateLimitPerMin, config.MaxRateLimitIPs)
	metricsCollector := metrics.New()
	metricsCollector.SetCacheSizeFunc(cacheManager.Size)
	metricsCollector.SetTrackedIPsFunc(rateLimiter.TrackedIPs, config.MaxRateLimitIPs)
	metricsCollector.SetConfig(config.BackendURL, config.RateLimitPerMin, config.CacheTTL)

	reverseProxy := proxy.NewWithOptions(
		config.BackendURL,
		cacheManager,
		rateLimiter,
		metricsCollector,
		proxy.Options{
			TrustProxyHeaders: config.TrustProxyHeaders,
			MaxCacheBodyBytes: config.MaxCacheBodyBytes,
			UpstreamTimeout:   config.UpstreamTimeout,
			Logger:            logger,
		},
	)

	healthHandler := securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if strings.Contains(r.Header.Get("Accept"), "application/json") {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	}))

	readyHandler := securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		addr := backendParsed.Host
		if _, _, err := net.SplitHostPort(addr); err != nil {
			if backendParsed.Scheme == "https" {
				addr = net.JoinHostPort(addr, "443")
			} else {
				addr = net.JoinHostPort(addr, "80")
			}
		}
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  "unavailable",
				"backend": config.BackendURL,
			})
			return
		}
		_ = conn.Close()
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "ready",
			"backend": config.BackendURL,
		})
	}))

	mountAdminRoutes := func(m *http.ServeMux) {
		uiSub, err := fs.Sub(embeddedUI, "ui")
		if err != nil {
			logger.Warn("UI assets not available", "error", err)
		} else {
			indexHTML, readErr := fs.ReadFile(uiSub, "index.html")
			serveIndex := securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if readErr != nil {
					http.Error(w, "UI unavailable", http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
				_, _ = w.Write(indexHTML)
			}))
			fileServer := http.FileServer(http.FS(uiSub))
			m.Handle("/", securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".html") {
					w.Header().Set("Cache-Control", "no-cache")
				}
				fileServer.ServeHTTP(w, r)
			})))
			// Clean SPA routes so direct links work everywhere (even if #fragments are stripped)
			for _, route := range []string{"/dashboard", "/dashboard/", "/dashboard/overview", "/dashboard/logs", "/dashboard/metrics", "/dashboard/health", "/logs"} {
				m.Handle(route, serveIndex)
			}
		}
		m.Handle("/metrics", securityHeaders(http.HandlerFunc(metricsCollector.HandleMetrics)))
		m.Handle("/metrics.json", securityHeaders(http.HandlerFunc(metricsCollector.HandleJSONMetrics)))
		m.Handle("/requests.json", securityHeaders(http.HandlerFunc(metricsCollector.HandleRecentRequests)))
		m.Handle("/ready", readyHandler)
	}

	proxyMux := http.NewServeMux()
	proxyMux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	proxyMux.HandleFunc("/proxy", func(w http.ResponseWriter, r *http.Request) {
		target := "/proxy/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	})
	proxyMux.Handle("/proxy/", http.StripPrefix("/proxy", http.HandlerFunc(reverseProxy.HandleRequest)))
	proxyMux.Handle("/health", healthHandler)

	timeouts := serverTimeouts{Read: config.ReadTimeout, Write: config.WriteTimeout, Idle: config.IdleTimeout}
	var adminServer *http.Server
	if config.AdminPort != "" && config.AdminPort != config.Port {
		adminMux := http.NewServeMux()
		adminMux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		adminMux.Handle("/health", healthHandler)
		mountAdminRoutes(adminMux)

		adminServer = newHTTPServer(":"+config.AdminPort, adminMux, timeouts)
		go func() {
			logger.Info("starting goproxy admin server", "port", config.AdminPort)
			if err := adminServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Error("admin server error", "error", err)
				os.Exit(1)
			}
		}()
	} else {
		mountAdminRoutes(proxyMux)
	}

	proxyServer := newHTTPServer(":"+config.Port, proxyMux, timeouts)
	go func() {
		logger.Info("starting goproxy server",
			"port", config.Port,
			"admin_port", config.AdminPort,
			"backend", config.BackendURL,
			"rate_limit_per_min", config.RateLimitPerMin,
			"max_rate_limit_ips", config.MaxRateLimitIPs,
			"trust_proxy", config.TrustProxyHeaders,
			"cache_ttl", config.CacheTTL.String(),
			"max_cache_entries", config.MaxCacheEntries,
			"max_cache_body_bytes", config.MaxCacheBodyBytes,
			"log_format", config.LogFormat,
		)
		if err := proxyServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("proxy server error", "error", err)
			os.Exit(1)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logger.Info("shutting down server gracefully")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := proxyServer.Shutdown(ctx); err != nil {
		logger.Error("proxy graceful shutdown error", "error", err)
	}
	if adminServer != nil {
		if err := adminServer.Shutdown(ctx); err != nil {
			logger.Error("admin graceful shutdown error", "error", err)
		}
	}

	cacheManager.Close()
	rateLimiter.Close()
	logger.Info("server stopped")
}

type serverTimeouts struct {
	Read, Write, Idle time.Duration
}

func newHTTPServer(addr string, handler http.Handler, timeouts serverTimeouts) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       timeouts.Read,
		WriteTimeout:      timeouts.Write,
		IdleTimeout:       timeouts.Idle,
		MaxHeaderBytes:    1 << 20, // 1 MiB
	}
}

func initLogger(format string) *slog.Logger {
	opts := &slog.HandlerOptions{Level: slog.LevelInfo}
	if strings.EqualFold(format, "text") {
		return slog.New(slog.NewTextHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, opts))
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		if r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".html") {
			w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'")
		}
		next.ServeHTTP(w, r)
	})
}

type fileConfig struct {
	Port              *string `json:"port"`
	AdminPort         *string `json:"admin_port"`
	BackendURL        *string `json:"backend"`
	RateLimitPerMin   *int    `json:"rate_limit"`
	MaxRateLimitIPs   *int    `json:"max_rate_limit_ips"`
	CacheTTL          *string `json:"cache_ttl"`
	MaxCacheEntries   *int    `json:"max_cache_entries"`
	MaxCacheBodyBytes *int    `json:"max_cache_body_bytes"`
	TrustProxyHeaders *bool   `json:"trust_proxy"`
	UpstreamTimeout   *string `json:"upstream_timeout"`
	ReadTimeout       *string `json:"read_timeout"`
	WriteTimeout      *string `json:"write_timeout"`
	IdleTimeout       *string `json:"idle_timeout"`
	LogFormat         *string `json:"log_format"`
}

func defaultConfig() *Config {
	return &Config{
		Port:              "8080",
		AdminPort:         "",
		BackendURL:        "http://localhost:8081",
		RateLimitPerMin:   100,
		MaxRateLimitIPs:   ratelimit.DefaultMaxIPs,
		CacheTTL:          5 * time.Minute,
		MaxCacheEntries:   cache.DefaultMaxEntries,
		MaxCacheBodyBytes: proxy.DefaultMaxCacheBodyBytes,
		TrustProxyHeaders: false,
		UpstreamTimeout:   proxy.DefaultUpstreamTimeout,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		LogFormat:         "json",
	}
}

func loadConfigFile(path string, cfg *Config) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open -config %q: %w", path, err)
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()

	var fc fileConfig
	if err := dec.Decode(&fc); err != nil {
		return fmt.Errorf("parse -config %q: %w", path, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("parse -config %q: unexpected trailing data", path)
		}
		return fmt.Errorf("parse -config %q: %w", path, err)
	}

	if fc.Port != nil {
		cfg.Port = *fc.Port
	}
	if fc.AdminPort != nil {
		cfg.AdminPort = *fc.AdminPort
	}
	if fc.BackendURL != nil {
		cfg.BackendURL = *fc.BackendURL
	}
	if fc.RateLimitPerMin != nil {
		cfg.RateLimitPerMin = *fc.RateLimitPerMin
	}
	if fc.MaxRateLimitIPs != nil {
		cfg.MaxRateLimitIPs = *fc.MaxRateLimitIPs
	}
	if fc.CacheTTL != nil {
		d, err := time.ParseDuration(*fc.CacheTTL)
		if err != nil {
			return fmt.Errorf("parse -config %q: invalid cache_ttl %q: %w", path, *fc.CacheTTL, err)
		}
		cfg.CacheTTL = d
	}
	if fc.MaxCacheEntries != nil {
		cfg.MaxCacheEntries = *fc.MaxCacheEntries
	}
	if fc.MaxCacheBodyBytes != nil {
		cfg.MaxCacheBodyBytes = *fc.MaxCacheBodyBytes
	}
	if fc.TrustProxyHeaders != nil {
		cfg.TrustProxyHeaders = *fc.TrustProxyHeaders
	}
	if fc.UpstreamTimeout != nil {
		d, err := time.ParseDuration(*fc.UpstreamTimeout)
		if err != nil {
			return fmt.Errorf("parse -config %q: invalid upstream_timeout %q: %w", path, *fc.UpstreamTimeout, err)
		}
		cfg.UpstreamTimeout = d
	}
	if fc.ReadTimeout != nil {
		d, err := time.ParseDuration(*fc.ReadTimeout)
		if err != nil {
			return fmt.Errorf("parse -config %q: invalid read_timeout %q: %w", path, *fc.ReadTimeout, err)
		}
		cfg.ReadTimeout = d
	}
	if fc.WriteTimeout != nil {
		d, err := time.ParseDuration(*fc.WriteTimeout)
		if err != nil {
			return fmt.Errorf("parse -config %q: invalid write_timeout %q: %w", path, *fc.WriteTimeout, err)
		}
		cfg.WriteTimeout = d
	}
	if fc.IdleTimeout != nil {
		d, err := time.ParseDuration(*fc.IdleTimeout)
		if err != nil {
			return fmt.Errorf("parse -config %q: invalid idle_timeout %q: %w", path, *fc.IdleTimeout, err)
		}
		cfg.IdleTimeout = d
	}
	if fc.LogFormat != nil {
		cfg.LogFormat = *fc.LogFormat
	}
	return nil
}

func parseFlags(args []string) (*Config, error) {
	cfg := defaultConfig()
	flags := flag.NewFlagSet("goproxy", flag.ContinueOnError)
	configPath := flags.String("config", "", "Path to JSON configuration file (CLI flags override file values)")
	port := flags.String("port", cfg.Port, "Port for proxy traffic")
	adminPort := flags.String("admin-port", cfg.AdminPort, "Optional separate port for UI, /metrics, /metrics.json, /requests.json, and /ready (recommended for production)")
	backendURL := flags.String("backend", cfg.BackendURL, "Backend URL to proxy to")
	rateLimitPerMin := flags.Int("rate-limit", cfg.RateLimitPerMin, "Rate limit per IP per minute")
	maxRateLimitIPs := flags.Int("max-rate-limit-ips", cfg.MaxRateLimitIPs, "Maximum number of client IPs tracked by the rate limiter")
	cacheTTL := flags.Duration("cache-ttl", cfg.CacheTTL, "Maximum cache TTL for GET responses")
	maxCacheEntries := flags.Int("max-cache-entries", cfg.MaxCacheEntries, "Maximum number of cached responses")
	maxCacheBodyBytes := flags.Int("max-cache-body-bytes", cfg.MaxCacheBodyBytes, "Maximum response body size to cache in bytes")
	trustProxyHeaders := flags.Bool("trust-proxy", cfg.TrustProxyHeaders, "Trust X-Forwarded-For and X-Real-IP headers for client IP")
	upstreamTimeout := flags.Duration("upstream-timeout", cfg.UpstreamTimeout, "Timeout waiting for backend response headers")
	readTimeout := flags.Duration("read-timeout", cfg.ReadTimeout, "Timeout for reading the entire request (0 disables)")
	writeTimeout := flags.Duration("write-timeout", cfg.WriteTimeout, "Timeout for writing the response (0 disables; use for streaming)")
	idleTimeout := flags.Duration("idle-timeout", cfg.IdleTimeout, "Keep-alive idle timeout (0 uses read timeout)")
	logFormat := flags.String("log-format", cfg.LogFormat, "Structured log format: json or text")

	if err := flags.Parse(args); err != nil {
		return nil, err
	}
	if *configPath != "" {
		if err := loadConfigFile(*configPath, cfg); err != nil {
			return nil, err
		}
	}

	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "port":
			cfg.Port = *port
		case "admin-port":
			cfg.AdminPort = *adminPort
		case "backend":
			cfg.BackendURL = *backendURL
		case "rate-limit":
			cfg.RateLimitPerMin = *rateLimitPerMin
		case "max-rate-limit-ips":
			cfg.MaxRateLimitIPs = *maxRateLimitIPs
		case "cache-ttl":
			cfg.CacheTTL = *cacheTTL
		case "max-cache-entries":
			cfg.MaxCacheEntries = *maxCacheEntries
		case "max-cache-body-bytes":
			cfg.MaxCacheBodyBytes = *maxCacheBodyBytes
		case "trust-proxy":
			cfg.TrustProxyHeaders = *trustProxyHeaders
		case "upstream-timeout":
			cfg.UpstreamTimeout = *upstreamTimeout
		case "read-timeout":
			cfg.ReadTimeout = *readTimeout
		case "write-timeout":
			cfg.WriteTimeout = *writeTimeout
		case "idle-timeout":
			cfg.IdleTimeout = *idleTimeout
		case "log-format":
			cfg.LogFormat = *logFormat
		}
	})

	if cfg.RateLimitPerMin < 1 {
		return nil, fmt.Errorf("-rate-limit must be at least 1")
	}
	if cfg.MaxRateLimitIPs < 1 {
		return nil, fmt.Errorf("-max-rate-limit-ips must be at least 1")
	}
	if cfg.CacheTTL <= 0 {
		return nil, fmt.Errorf("-cache-ttl must be greater than 0")
	}
	if cfg.MaxCacheEntries < 1 {
		return nil, fmt.Errorf("-max-cache-entries must be at least 1")
	}
	if cfg.MaxCacheBodyBytes < 1 {
		return nil, fmt.Errorf("-max-cache-body-bytes must be at least 1")
	}
	if cfg.UpstreamTimeout <= 0 {
		return nil, fmt.Errorf("-upstream-timeout must be greater than 0")
	}
	for _, timeout := range []struct {
		name  string
		value time.Duration
	}{{"read-timeout", cfg.ReadTimeout}, {"write-timeout", cfg.WriteTimeout}, {"idle-timeout", cfg.IdleTimeout}} {
		if timeout.value < 0 {
			return nil, fmt.Errorf("-%s must not be negative", timeout.name)
		}
	}
	portNumber, err := parsePortFlag("port", cfg.Port)
	if err != nil {
		return nil, err
	}
	if cfg.AdminPort != "" {
		adminPortNumber, err := parsePortFlag("admin-port", cfg.AdminPort)
		if err != nil {
			return nil, err
		}
		if adminPortNumber == portNumber {
			return nil, fmt.Errorf("-admin-port must differ from -port")
		}
	}

	return cfg, nil
}

func parsePortFlag(name, value string) (int, error) {
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("-%s must be between 1 and 65535", name)
	}
	return port, nil
}
