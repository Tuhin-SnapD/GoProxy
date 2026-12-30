package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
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

	"goproxy/cache"
	"goproxy/metrics"
	"goproxy/proxy"
	"goproxy/ratelimit"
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

func parseFlags(args []string) (*Config, error) {
	flags := flag.NewFlagSet("goproxy", flag.ContinueOnError)
	port := flags.String("port", "8080", "Port for proxy traffic")
	adminPort := flags.String("admin-port", "", "Optional separate port for UI, /metrics, /metrics.json, /requests.json, and /ready (recommended for production)")
	backendURL := flags.String("backend", "http://localhost:8081", "Backend URL to proxy to")
	rateLimitPerMin := flags.Int("rate-limit", 100, "Rate limit per IP per minute")
	maxRateLimitIPs := flags.Int("max-rate-limit-ips", ratelimit.DefaultMaxIPs, "Maximum number of client IPs tracked by the rate limiter")
	cacheTTL := flags.Duration("cache-ttl", 5*time.Minute, "Maximum cache TTL for GET responses")
	maxCacheEntries := flags.Int("max-cache-entries", cache.DefaultMaxEntries, "Maximum number of cached responses")
	maxCacheBodyBytes := flags.Int("max-cache-body-bytes", proxy.DefaultMaxCacheBodyBytes, "Maximum response body size to cache in bytes")
	trustProxyHeaders := flags.Bool("trust-proxy", false, "Trust X-Forwarded-For and X-Real-IP headers for client IP")
	upstreamTimeout := flags.Duration("upstream-timeout", proxy.DefaultUpstreamTimeout, "Timeout waiting for backend response headers")
	readTimeout := flags.Duration("read-timeout", 30*time.Second, "Timeout for reading the entire request (0 disables)")
	writeTimeout := flags.Duration("write-timeout", 30*time.Second, "Timeout for writing the response (0 disables; use for streaming)")
	idleTimeout := flags.Duration("idle-timeout", 60*time.Second, "Keep-alive idle timeout (0 uses read timeout)")
	logFormat := flags.String("log-format", "json", "Structured log format: json or text")

	if err := flags.Parse(args); err != nil {
		return nil, err
	}
	if *rateLimitPerMin < 1 {
		return nil, fmt.Errorf("-rate-limit must be at least 1")
	}
	if *maxRateLimitIPs < 1 {
		return nil, fmt.Errorf("-max-rate-limit-ips must be at least 1")
	}
	if *cacheTTL <= 0 {
		return nil, fmt.Errorf("-cache-ttl must be greater than 0")
	}
	if *maxCacheEntries < 1 {
		return nil, fmt.Errorf("-max-cache-entries must be at least 1")
	}
	if *maxCacheBodyBytes < 1 {
		return nil, fmt.Errorf("-max-cache-body-bytes must be at least 1")
	}
	if *upstreamTimeout <= 0 {
		return nil, fmt.Errorf("-upstream-timeout must be greater than 0")
	}
	for _, timeout := range []struct {
		name  string
		value time.Duration
	}{{"read-timeout", *readTimeout}, {"write-timeout", *writeTimeout}, {"idle-timeout", *idleTimeout}} {
		if timeout.value < 0 {
			return nil, fmt.Errorf("-%s must not be negative", timeout.name)
		}
	}
	portNumber, err := parsePortFlag("port", *port)
	if err != nil {
		return nil, err
	}
	if *adminPort != "" {
		adminPortNumber, err := parsePortFlag("admin-port", *adminPort)
		if err != nil {
			return nil, err
		}
		if adminPortNumber == portNumber {
			return nil, fmt.Errorf("-admin-port must differ from -port")
		}
	}

	return &Config{
		Port:              *port,
		AdminPort:         *adminPort,
		BackendURL:        *backendURL,
		RateLimitPerMin:   *rateLimitPerMin,
		MaxRateLimitIPs:   *maxRateLimitIPs,
		CacheTTL:          *cacheTTL,
		MaxCacheEntries:   *maxCacheEntries,
		MaxCacheBodyBytes: *maxCacheBodyBytes,
		TrustProxyHeaders: *trustProxyHeaders,
		UpstreamTimeout:   *upstreamTimeout,
		ReadTimeout:       *readTimeout,
		WriteTimeout:      *writeTimeout,
		IdleTimeout:       *idleTimeout,
		LogFormat:         *logFormat,
	}, nil
}

func parsePortFlag(name, value string) (int, error) {
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("-%s must be between 1 and 65535", name)
	}
	return port, nil
}
