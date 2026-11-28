package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/medunes/docker-dns/internal/cache"
	"github.com/medunes/docker-dns/internal/docker"
	"github.com/medunes/docker-dns/internal/monitor"
	"github.com/miekg/dns"
)

type mockMonitorDockerClient struct {
	mockDockerClient
}

func (m *mockMonitorDockerClient) Ping(_ context.Context) (string, error) {
	return "1.47", nil
}

func (m *mockMonitorDockerClient) ExecDNSProbe(_ context.Context, containerName, _ string) (docker.ProbeResult, error) {
	return docker.ProbeResult{Mode: "exec", Container: containerName, Nameservers: []string{"127.0.0.11"}}, nil
}

func (m *mockMonitorDockerClient) RunEphemeralDNSProbe(_ context.Context, _ docker.EphemeralProbeOptions) (docker.ProbeResult, error) {
	return docker.ProbeResult{Mode: "ephemeral", Image: "busybox:latest", Nameservers: []string{"1.1.1.1"}}, nil
}

func TestHTTPMonitor_Disabled(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.MonitorEnabled = false

	c := cache.New(cfg.TTL, cfg.MaxCacheSize)
	defer c.Stop()

	srv := New(cfg, c, noopDocker(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	handler := srv.newHTTPServer().Handler

	// /health returns plain ok
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/health code = %d, want 200", rec.Code)
	}
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	if health["status"] != "ok" {
		t.Errorf("/health status = %v, want ok", health["status"])
	}

	// /monitor returns 404
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/monitor", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("/monitor code = %d, want 404", rec.Code)
	}

	// /monitor/run returns 404
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/monitor/run", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("/monitor/run code = %d, want 404", rec.Code)
	}

	// /metrics reports monitor_enabled=false
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics code = %d, want 200", rec.Code)
	}
	var metrics map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &metrics); err != nil {
		t.Fatalf("decode /metrics: %v", err)
	}
	if enabled, ok := metrics["monitor_enabled"].(bool); !ok || enabled {
		t.Errorf("monitor_enabled = %v, want false", metrics["monitor_enabled"])
	}
}

func TestHTTPMonitor_EnabledEndpoints(t *testing.T) {
	upstream := startFakeUpstream(t, "104.16.132.229", dns.RcodeSuccess)

	httpProbeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer httpProbeSrv.Close()

	cfg := defaultTestConfig()
	cfg.Resolvers = []string{upstream}
	cfg.MonitorEnabled = true
	cfg.MonitorInterval = 10 * time.Minute
	cfg.MonitorTimeout = 2 * time.Second
	cfg.MonitorInternetDomains = nil // skip OS resolver to avoid external network dependency
	cfg.MonitorInternetIPs = []string{httpProbeSrv.Listener.Addr().String()}
	cfg.MonitorPublicDNS = []string{upstream}
	cfg.MonitorHTTPURL = httpProbeSrv.URL
	cfg.MonitorDockerProbe = true
	cfg.MonitorDockerProbeImages = []string{"busybox:latest"}

	c := cache.New(cfg.TTL, cfg.MaxCacheSize)
	defer c.Stop()

	dc := &mockMonitorDockerClient{
		mockDockerClient: mockDockerClient{
			ipsFunc: func(_ context.Context, _ string) ([]string, error) { return nil, nil },
		},
	}

	srv := New(cfg, c, dc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	handler := srv.newHTTPServer().Handler

	// Method validation
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/monitor", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /monitor = %d, want 405", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/monitor/run", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /monitor/run = %d, want 405", rec.Code)
	}

	// /health before first run shows pending
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/health code = %d, want 200", rec.Code)
	}
	var preHealth map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &preHealth); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	monObj, _ := preHealth["monitor"].(map[string]any)
	if monObj["status"] != "pending" {
		t.Errorf("pre-run monitor status = %v, want pending", monObj["status"])
	}

	// GET /monitor runs initial check on-demand and returns structured Report
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/monitor", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /monitor code = %d, want 200", rec.Code)
	}
	var rep1 monitor.Report
	if err := json.Unmarshal(rec.Body.Bytes(), &rep1); err != nil {
		t.Fatalf("decode /monitor: %v", err)
	}
	if rep1.Summary.Total == 0 {
		t.Fatalf("expected non-empty check list in report")
	}
	if rep1.Status == monitor.StatusFail {
		t.Fatalf("unexpected fail status: %s (checks: %+v)", rep1.Diagnosis, rep1.Checks)
	}

	// POST /monitor/run executes a second run
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/monitor/run", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /monitor/run code = %d, want 200", rec.Code)
	}

	// /metrics reflects 2 runs
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics code = %d, want 200", rec.Code)
	}
	var metrics map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &metrics); err != nil {
		t.Fatalf("decode /metrics: %v", err)
	}
	if enabled, _ := metrics["monitor_enabled"].(bool); !enabled {
		t.Errorf("monitor_enabled = %v, want true", metrics["monitor_enabled"])
	}
	if runs, _ := metrics["monitor_runs_total"].(float64); runs != 2 {
		t.Errorf("monitor_runs_total = %v, want 2", runs)
	}

	// /health now reflects monitor report details
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health code = %d, want 200", rec.Code)
	}
	var postHealth map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &postHealth); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	postMon, _ := postHealth["monitor"].(map[string]any)
	if postMon["diagnosis"] == "" {
		t.Errorf("expected diagnosis in /health monitor summary, got %+v", postMon)
	}
}
