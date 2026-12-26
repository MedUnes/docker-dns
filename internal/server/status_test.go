package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/medunes/docker-dns/internal/cache"
	"github.com/medunes/docker-dns/internal/logbuf"
	"github.com/miekg/dns"
)

func TestHTTPStatus_DashboardAndLogs(t *testing.T) {
	upstream := startFakeUpstream(t, "104.16.132.229", dns.RcodeSuccess)
	httpProbeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer httpProbeSrv.Close()

	cfg := defaultTestConfig()
	cfg.Resolvers = []string{upstream}
	cfg.MonitorEnabled = true
	cfg.MonitorInterval = 10 * time.Minute
	cfg.MonitorTimeout = 2 * time.Second
	cfg.MonitorInternetDomains = nil
	cfg.MonitorInternetIPs = []string{httpProbeSrv.Listener.Addr().String()}
	cfg.MonitorPublicDNS = []string{upstream}
	cfg.MonitorHTTPURL = httpProbeSrv.URL
	cfg.MonitorDockerProbe = true
	cfg.MonitorDockerProbeImages = []string{"busybox:latest"}
	cfg.StatusLogSize = 50
	cfg.StatusLogLimit = 10
	cfg.StatusRefresh = 15

	c := cache.New(cfg.TTL, cfg.MaxCacheSize)
	defer c.Stop()

	buf := logbuf.New(cfg.StatusLogSize)
	baseHandler := slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelInfo})
	logger := slog.New(buf.WrapHandler(baseHandler, slog.LevelInfo))

	dc := &mockMonitorDockerClient{
		mockDockerClient: mockDockerClient{
			ipsFunc: func(_ context.Context, name string) ([]string, error) {
				if name == "web" {
					return []string{"172.17.0.5"}, nil
				}
				return nil, nil
			},
		},
	}

	srv := New(cfg, c, dc, logger)
	srv.SetLogBuffer(buf)

	// Trigger a monitor run so /status has real healthpoints and a monitor log entry.
	srv.monitor.RunOnce(context.Background())

	// Seed a few DNS log entries directly and via query simulation.
	srv.recordDNSLog("INFO", "resolved container", map[string]any{
		"domain": "web.docker",
		"type":   "A",
		"ips":    "172.17.0.5",
		"rcode":  "NOERROR",
	})
	srv.recordDNSLog("WARN", "query rate limited", map[string]any{
		"domain": "spam.docker",
		"client": "10.0.0.9",
		"rcode":  "REFUSED",
	})

	handler := srv.newHTTPServer().Handler

	// 1. GET /status?logs=2&refresh=45
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status?logs=2&refresh=45", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status code = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	body := rec.Body.String()
	const wantLogo = "https://github.com/MedUnes/docker-dns/raw/master/logo.png"
	if !strings.Contains(body, wantLogo) {
		t.Errorf("/status HTML missing expected logo URL %q", wantLogo)
	}

	// Extract and validate embedded initial JSON payload.
	const startTag = `<script id="initial-data" type="application/json">`
	startIdx := strings.Index(body, startTag)
	if startIdx < 0 {
		t.Fatalf("embedded initial-data script tag not found")
	}
	rest := body[startIdx+len(startTag):]
	endIdx := strings.Index(rest, "</script>")
	if endIdx < 0 {
		t.Fatalf("closing </script> tag not found")
	}
	var embedded statusPayload
	if err := json.Unmarshal([]byte(rest[:endIdx]), &embedded); err != nil {
		t.Fatalf("embedded initial JSON invalid: %v\nraw: %s", err, rest[:endIdx])
	}
	if embedded.LogLimit != 2 {
		t.Errorf("embedded.LogLimit = %d, want 2", embedded.LogLimit)
	}
	if embedded.RefreshSeconds != 45 {
		t.Errorf("embedded.RefreshSeconds = %d, want 45", embedded.RefreshSeconds)
	}
	if len(embedded.Logs) != 2 {
		t.Errorf("len(embedded.Logs) = %d, want 2", len(embedded.Logs))
	}
	if embedded.Monitor == nil || len(embedded.Monitor.Checks) == 0 {
		t.Errorf("expected populated monitor healthpoints in embedded payload")
	}

	// 2. GET /status/data?logs=5
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status/data?logs=5", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status/data code = %d, want 200", rec.Code)
	}
	var data statusPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatalf("decode /status/data: %v", err)
	}
	if data.LogLimit != 5 {
		t.Errorf("data.LogLimit = %d, want 5", data.LogLimit)
	}
	if len(data.Logs) < 2 {
		t.Errorf("expected >= 2 log entries, got %d", len(data.Logs))
	}

	// 3. Filter DNS warnings independently of host-dependent monitor warnings.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/logs?limit=10&source=dns&level=warn", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /logs code = %d, want 200", rec.Code)
	}
	var logsResp struct {
		Limit    int            `json:"limit"`
		Capacity int            `json:"capacity"`
		Count    int            `json:"count"`
		Entries  []logbuf.Entry `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &logsResp); err != nil {
		t.Fatalf("decode /logs: %v", err)
	}
	if logsResp.Count != 1 || len(logsResp.Entries) != 1 || logsResp.Entries[0].Message != "query rate limited" {
		t.Errorf("filtered /logs = %+v, want 1 DNS warn entry", logsResp)
	}

	// 4. Method validation
	for _, path := range []string{"/status", "/status/data", "/logs"} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s code = %d, want 405", path, rec.Code)
		}
	}
}

func TestDNSQueriesPopulateStatusLogs(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.StatusLogSize = 20
	cfg.StatusLogLimit = 10

	dc := &mockDockerClient{
		ipsFunc: func(_ context.Context, name string) ([]string, error) {
			if name == "api" {
				return []string{"172.18.0.4"}, nil
			}
			return nil, nil
		},
	}

	c := cache.New(cfg.TTL, cfg.MaxCacheSize)
	defer c.Stop()

	srv := New(cfg, c, dc, slog.New(slog.NewTextHandler(io.Discard, nil)))

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux := dns.NewServeMux()
	mux.HandleFunc(".", srv.HandleQuery)
	dnsSrv := &dns.Server{PacketConn: pc, Net: "udp", Handler: mux}
	started := make(chan struct{})
	dnsSrv.NotifyStartedFunc = func() { close(started) }
	go func() { _ = dnsSrv.ActivateAndServe() }()
	<-started
	t.Cleanup(func() { _ = dnsSrv.Shutdown() })

	resp := queryDNS(t, pc.LocalAddr().String(), "api.docker.", dns.TypeA)
	if resp.Rcode != dns.RcodeSuccess {
		t.Fatalf("expected NOERROR, got %s", dns.RcodeToString[resp.Rcode])
	}
	resp2 := queryDNS(t, pc.LocalAddr().String(), "missing.docker.", dns.TypeA)
	if resp2.Rcode != dns.RcodeNameError {
		t.Fatalf("expected NXDOMAIN, got %s", dns.RcodeToString[resp2.Rcode])
	}

	recent := srv.logBuf.Recent(10, "dns", "")
	if len(recent) < 2 {
		t.Fatalf("expected >= 2 DNS log entries, got %d", len(recent))
	}
	if recent[0].Message != "local container not found" {
		t.Errorf("newest log = %q, want %q", recent[0].Message, "local container not found")
	}
	if recent[1].Message != "resolved container" {
		t.Errorf("previous log = %q, want %q", recent[1].Message, "resolved container")
	}
}
