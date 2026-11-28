// Package server wires together the DNS handler, forwarder, cache, and Docker
// client into a runnable service with graceful shutdown.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/medunes/docker-dns/internal/cache"
	"github.com/medunes/docker-dns/internal/config"
	"github.com/medunes/docker-dns/internal/docker"
	"github.com/medunes/docker-dns/internal/logbuf"
	"github.com/medunes/docker-dns/internal/monitor"
	"github.com/miekg/dns"
	"golang.org/x/sync/singleflight"
)

// Server is the top-level DNS service.
type Server struct {
	cfg       *config.Config
	cache     *cache.Cache
	docker    docker.Client
	log       *slog.Logger
	metrics   *Metrics
	sfGroup   singleflight.Group
	forwarder *Forwarder
	rateLim   *RateLimiter
	monitor   *monitor.Monitor
	logBuf    *logbuf.Buffer
	startedAt time.Time
}

// New constructs a Server. All arguments are required.
func New(cfg *config.Config, c *cache.Cache, dc docker.Client, log *slog.Logger) *Server {
	s := &Server{
		cfg:       cfg,
		cache:     c,
		docker:    dc,
		log:       log,
		metrics:   newMetrics(),
		startedAt: time.Now().UTC(),
	}
	if cfg.StatusLogSize > 0 {
		s.logBuf = logbuf.New(cfg.StatusLogSize)
	}
	s.forwarder = newForwarder(cfg.Resolvers, cfg.ForwardTimeout, log, s.metrics)
	if cfg.RateLimit > 0 {
		s.rateLim = newRateLimiter(cfg.RateLimit, cfg.RateBurst, log)
	}
	if cfg.MonitorEnabled {
		var prober docker.MonitorClient
		if p, ok := dc.(docker.MonitorClient); ok {
			prober = p
		}
		s.monitor = monitor.New(cfg, prober, log)
	}
	return s
}

// SetLogBuffer replaces the server's in-memory log buffer (e.g. with one shared
// with an slog tee handler in main).
func (s *Server) SetLogBuffer(buf *logbuf.Buffer) {
	s.logBuf = buf
}

func (s *Server) recordDNSLog(level, msg string, attrs map[string]any) {
	if s.logBuf == nil {
		return
	}
	s.logBuf.Add(logbuf.Entry{
		Timestamp: time.Now().UTC(),
		Level:     level,
		Source:    "dns",
		Message:   msg,
		Attrs:     attrs,
	})
}

// Run starts the DNS servers (UDP + TCP), the optional HTTP server, and the
// optional periodic connectivity monitor. It blocks until ctx is cancelled,
// then performs a graceful drain.
func (s *Server) Run(ctx context.Context) error {
	mux := dns.NewServeMux()
	mux.HandleFunc(".", s.handleQuery)

	addr := fmt.Sprintf("%s:53", s.cfg.ListenIP)
	udpSrv := &dns.Server{Addr: addr, Net: "udp", Handler: mux}
	tcpSrv := &dns.Server{Addr: addr, Net: "tcp", Handler: mux}

	s.log.Info("starting DNS server",
		"addr", addr,
		"tlds", s.cfg.TLDs,
		"ttl", s.cfg.TTL,
		"resolvers", s.cfg.Resolvers,
	)

	errCh := make(chan error, 3)
	var wg sync.WaitGroup

	launch := func(srv *dns.Server, label string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := srv.ListenAndServe(); err != nil {
				errCh <- fmt.Errorf("%s: %w", label, err)
			}
		}()
	}
	launch(udpSrv, "udp dns")
	launch(tcpSrv, "tcp dns")

	var httpSrv *http.Server
	if s.cfg.HTTPAddr != "" {
		httpSrv = s.newHTTPServer()
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.log.Info("starting HTTP server", "addr", s.cfg.HTTPAddr)
			if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("http: %w", err)
			}
		}()
	}

	bgCtx, bgCancel := context.WithCancel(ctx)
	defer bgCancel()

	if s.rateLim != nil {
		go s.rateLim.cleanupLoop(bgCtx)
	}

	if s.monitor != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.monitor.Run(bgCtx)
		}()
	}

	select {
	case <-ctx.Done():
		s.log.Info("shutdown signal received")
	case err := <-errCh:
		s.log.Error("server error", "error", err)
		bgCancel()
		return err
	}

	bgCancel()
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if httpSrv != nil {
		_ = httpSrv.Shutdown(shutCtx)
	}
	_ = udpSrv.ShutdownContext(shutCtx)
	_ = tcpSrv.ShutdownContext(shutCtx)
	wg.Wait()

	s.log.Info("all servers stopped cleanly")
	return nil
}

func (s *Server) newHTTPServer() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.httpHealth)
	mux.HandleFunc("/metrics", s.httpMetrics)
	mux.HandleFunc("/monitor", s.httpMonitor)
	mux.HandleFunc("/monitor/run", s.httpMonitorRun)
	mux.HandleFunc("/status", s.httpStatus)
	mux.HandleFunc("/status/data", s.httpStatusData)
	mux.HandleFunc("/logs", s.httpLogs)
	return &http.Server{
		Addr:         s.cfg.HTTPAddr,
		Handler:      mux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 30 * time.Second,
	}
}

func (s *Server) httpHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.monitor == nil {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
		return
	}

	report, ok := s.monitor.Latest()
	if !ok {
		_, _ = w.Write([]byte(`{"status":"ok","monitor":{"status":"pending"}}`))
		return
	}

	overall := "ok"
	if report.Status == monitor.StatusWarn || report.Status == monitor.StatusFail {
		overall = "degraded"
	}

	payload := map[string]any{
		"status": overall,
		"monitor": map[string]any{
			"status":    report.Status,
			"diagnosis": report.Diagnosis,
			"last_run":  report.Timestamp,
			"dns_drift": report.Drift.Detected,
		},
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) httpMonitor(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method not allowed; use GET"}`))
		return
	}
	if s.monitor == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"connectivity monitor is disabled"}`))
		return
	}

	if r.URL.Query().Get("refresh") == "true" {
		report := s.monitor.RunOnce(r.Context())
		_ = json.NewEncoder(w).Encode(report)
		return
	}

	report, ok := s.monitor.Latest()
	if !ok {
		report = s.monitor.RunOnce(r.Context())
	}
	_ = json.NewEncoder(w).Encode(report)
}

func (s *Server) httpMonitorRun(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method not allowed; use POST"}`))
		return
	}
	if s.monitor == nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"connectivity monitor is disabled"}`))
		return
	}

	report := s.monitor.RunOnce(r.Context())
	_ = json.NewEncoder(w).Encode(report)
}

func (s *Server) httpMetrics(w http.ResponseWriter, _ *http.Request) {
	cs := s.cache.Stats()
	payload := map[string]any{
		"queries_total":   s.metrics.QueriesTotal.Load(),
		"cache_hits":      s.metrics.CacheHits.Load(),
		"cache_misses":    s.metrics.CacheMisses.Load(),
		"cache_entries":   cs.Entries,
		"docker_lookups":  s.metrics.DockerLookups.Load(),
		"docker_errors":   s.metrics.DockerErrors.Load(),
		"forward_queries": s.metrics.ForwardQueries.Load(),
		"forward_errors":  s.metrics.ForwardErrors.Load(),
		"rate_limited":    s.metrics.RateLimited.Load(),
		"monitor_enabled": s.monitor != nil,
	}
	if s.monitor != nil {
		ms := s.monitor.Stats()
		payload["monitor_runs_total"] = ms.RunsTotal
		payload["monitor_failures_total"] = ms.FailuresTotal
		payload["monitor_warnings_total"] = ms.WarningsTotal
		payload["monitor_dns_drift_total"] = ms.DNSDriftTotal
		payload["monitor_last_status"] = string(ms.LastStatus)
		payload["monitor_last_run_unix"] = ms.LastRunUnix
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}
