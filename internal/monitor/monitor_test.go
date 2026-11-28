package monitor

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/medunes/docker-dns/internal/config"
	"github.com/medunes/docker-dns/internal/docker"
)

type mockDockerProber struct {
	pingFunc      func(ctx context.Context) (string, error)
	execFunc      func(ctx context.Context, containerName, domain string) (docker.ProbeResult, error)
	ephemeralFunc func(ctx context.Context, opts docker.EphemeralProbeOptions) (docker.ProbeResult, error)
}

func (m *mockDockerProber) Ping(ctx context.Context) (string, error) {
	if m.pingFunc != nil {
		return m.pingFunc(ctx)
	}
	return "1.47", nil
}

func (m *mockDockerProber) ExecDNSProbe(ctx context.Context, containerName, domain string) (docker.ProbeResult, error) {
	if m.execFunc != nil {
		return m.execFunc(ctx, containerName, domain)
	}
	return docker.ProbeResult{Mode: "exec", Container: containerName, Nameservers: []string{"127.0.0.11"}, Output: "104.16.132.229"}, nil
}

func (m *mockDockerProber) RunEphemeralDNSProbe(ctx context.Context, opts docker.EphemeralProbeOptions) (docker.ProbeResult, error) {
	if m.ephemeralFunc != nil {
		return m.ephemeralFunc(ctx, opts)
	}
	return docker.ProbeResult{Mode: "ephemeral", Image: "busybox:latest", Nameservers: []string{"1.1.1.1"}, Output: "104.16.132.229"}, nil
}

type noopConn struct{ net.Conn }

func (noopConn) Close() error { return nil }

func newTestMonitor(t *testing.T, resolvContent, daemonContent string) (*Monitor, string, string) {
	t.Helper()
	dir := t.TempDir()
	resolvPath := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(resolvPath, []byte(resolvContent), 0o600); err != nil {
		t.Fatalf("write resolv.conf: %v", err)
	}
	daemonPath := filepath.Join(dir, "daemon.json")
	if daemonContent != "" {
		if err := os.WriteFile(daemonPath, []byte(daemonContent), 0o600); err != nil {
			t.Fatalf("write daemon.json: %v", err)
		}
	}

	cfg := &config.Config{
		ListenIP:                 "127.0.0.153",
		TLDs:                     []string{"docker"},
		TTL:                      300 * time.Second,
		Resolvers:                []string{"8.8.8.8", "1.1.1.1"},
		LogLevel:                 "error",
		DockerTimeout:            2 * time.Second,
		ForwardTimeout:           2 * time.Second,
		MonitorEnabled:           true,
		MonitorInterval:          10 * time.Minute,
		MonitorTimeout:           2 * time.Second,
		MonitorInternetDomains:   []string{"cloudflare.com"},
		MonitorInternetIPs:       []string{"1.1.1.1", "8.8.8.8"},
		MonitorPublicDNS:         []string{"1.1.1.1"},
		MonitorHTTPURL:           "https://cloudflare.com/cdn-cgi/trace",
		MonitorDockerProbe:       true,
		MonitorDockerProbeImages: []string{"busybox:latest", "alpine:latest"},
		MonitorDockerPull:        false,
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := New(cfg, &mockDockerProber{}, logger)
	m.resolvConfPath = resolvPath
	m.dockerDaemonPath = daemonPath

	// Default all network probes to healthy mocks.
	m.dialFunc = func(_ context.Context, _, _ string) (net.Conn, error) {
		return noopConn{}, nil
	}
	m.osLookupFunc = func(_ context.Context, _ string) ([]string, error) {
		return []string{"104.16.132.229"}, nil
	}
	m.dnsQueryFunc = func(_ context.Context, _, _ string) ([]string, error) {
		return []string{"104.16.132.229"}, nil
	}
	m.httpGetFunc = func(_ context.Context, _ string) (int, error) {
		return 200, nil
	}

	return m, resolvPath, daemonPath
}

func TestInspectHostDNS_LoopbackDetectionAndDaemonJSON(t *testing.T) {
	dir := t.TempDir()
	resolv := filepath.Join(dir, "resolv.conf")
	daemon := filepath.Join(dir, "daemon.json")

	err := os.WriteFile(resolv, []byte("# comment\nnameserver 127.0.0.53 # systemd-resolved\nsearch lan.home\noptions edns0 trust-ad\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	s, err := InspectHostDNS(resolv, daemon)
	if err != nil {
		t.Fatalf("InspectHostDNS: %v", err)
	}
	if !s.LoopbackOnly {
		t.Error("expected LoopbackOnly=true for 127.0.0.53")
	}
	if s.DockerDaemonFound {
		t.Error("expected DockerDaemonFound=false when daemon.json missing")
	}
	if len(s.Nameservers) != 1 || s.Nameservers[0] != "127.0.0.53" {
		t.Errorf("unexpected nameservers: %v", s.Nameservers)
	}
	if len(s.SearchDomains) != 1 || s.SearchDomains[0] != "lan.home" {
		t.Errorf("unexpected search domains: %v", s.SearchDomains)
	}
	if s.Fingerprint == "" {
		t.Error("expected non-empty fingerprint")
	}

	// Now add daemon.json with explicit dns.
	if err := os.WriteFile(daemon, []byte(`{"dns": ["1.1.1.1", "8.8.8.8"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s2, err := InspectHostDNS(resolv, daemon)
	if err != nil {
		t.Fatalf("InspectHostDNS with daemon.json: %v", err)
	}
	if !s2.DockerDaemonFound {
		t.Error("expected DockerDaemonFound=true")
	}
	if len(s2.DockerDNS) != 2 || s2.DockerDNS[0] != "1.1.1.1" {
		t.Errorf("unexpected DockerDNS: %v", s2.DockerDNS)
	}
	if s2.Fingerprint == s.Fingerprint {
		t.Error("expected fingerprint to change when daemon.json dns added")
	}
}

func TestMonitor_AllHealthyAndDriftLifecycle(t *testing.T) {
	m, resolvPath, _ := newTestMonitor(t, "nameserver 1.1.1.1\n", "")

	// 1st run: establishes baseline, everything OK.
	r1 := m.RunOnce(context.Background())
	if r1.Status != StatusOK {
		t.Fatalf("run 1: got status %s (%s), want ok", r1.Status, r1.Diagnosis)
	}
	if !r1.Drift.BaselineEstablished || r1.Drift.Detected {
		t.Errorf("run 1 drift: %+v", r1.Drift)
	}

	// 2nd run: steady state, no drift.
	r2 := m.RunOnce(context.Background())
	if r2.Status != StatusOK {
		t.Fatalf("run 2: got status %s (%s), want ok", r2.Status, r2.Diagnosis)
	}
	if r2.Drift.Detected {
		t.Error("run 2: unexpected drift in steady state")
	}

	// 3rd run: modify resolv.conf -> drift warning!
	if err := os.WriteFile(resolvPath, []byte("nameserver 9.9.9.9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r3 := m.RunOnce(context.Background())
	if r3.Status != StatusWarn {
		t.Fatalf("run 3: got status %s (%s), want warn", r3.Status, r3.Diagnosis)
	}
	if !r3.Drift.Detected {
		t.Fatal("run 3: expected drift to be detected")
	}
	if !strings.Contains(r3.Drift.Summary, "9.9.9.9") {
		t.Errorf("run 3: drift summary missing new nameserver: %q", r3.Drift.Summary)
	}

	// 4th run: new steady state -> returns to OK.
	r4 := m.RunOnce(context.Background())
	if r4.Status != StatusOK {
		t.Fatalf("run 4: got status %s (%s), want ok", r4.Status, r4.Diagnosis)
	}

	stats := m.Stats()
	if stats.RunsTotal != 4 || stats.WarningsTotal != 1 || stats.DNSDriftTotal != 1 || stats.FailuresTotal != 0 {
		t.Errorf("unexpected stats: %+v", stats)
	}
}

func TestMonitor_LoopbackResolvConfWarning(t *testing.T) {
	m, _, _ := newTestMonitor(t, "nameserver 127.0.0.53\n", "")

	r := m.RunOnce(context.Background())
	if r.Status != StatusWarn {
		t.Fatalf("expected warn for loopback-only resolv.conf without daemon.json dns, got %s (%s)", r.Status, r.Diagnosis)
	}
	if !strings.Contains(r.Diagnosis, "loopback-only") {
		t.Errorf("diagnosis should mention loopback-only: %q", r.Diagnosis)
	}
}

func TestMonitor_RootCauseDiagnosisMatrix(t *testing.T) {
	t.Run("WAN outage", func(t *testing.T) {
		m, _, _ := newTestMonitor(t, "nameserver 1.1.1.1\n", "")
		m.dialFunc = func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, errors.New("network unreachable")
		}
		r := m.RunOnce(context.Background())
		if r.Status != StatusFail || !strings.Contains(r.Diagnosis, "WAN/internet outage") {
			t.Errorf("got %s: %s", r.Status, r.Diagnosis)
		}
	})

	t.Run("Port 53 blocked", func(t *testing.T) {
		m, _, _ := newTestMonitor(t, "nameserver 1.1.1.1\n", "")
		m.dnsQueryFunc = func(_ context.Context, _, _ string) ([]string, error) {
			return nil, errors.New("i/o timeout")
		}
		r := m.RunOnce(context.Background())
		if r.Status != StatusFail || !strings.Contains(r.Diagnosis, "port 53") {
			t.Errorf("got %s: %s", r.Status, r.Diagnosis)
		}
	})

	t.Run("Configured resolvers down while public DNS OK", func(t *testing.T) {
		m, _, _ := newTestMonitor(t, "nameserver 1.1.1.1\n", "")
		m.cfg.Resolvers = []string{"192.168.1.53"}
		m.cfg.MonitorPublicDNS = []string{"1.1.1.1"}
		m.dnsQueryFunc = func(_ context.Context, serverAddr, _ string) ([]string, error) {
			if strings.HasPrefix(serverAddr, "192.168.1.53") {
				return nil, errors.New("timeout")
			}
			return []string{"104.16.132.229"}, nil
		}
		r := m.RunOnce(context.Background())
		if r.Status != StatusFail || !strings.Contains(r.Diagnosis, "configured upstream resolvers") {
			t.Errorf("got %s: %s", r.Status, r.Diagnosis)
		}
	})

	t.Run("OS resolver failing while direct DNS OK", func(t *testing.T) {
		m, _, _ := newTestMonitor(t, "nameserver 1.1.1.1\n", "")
		m.osLookupFunc = func(_ context.Context, _ string) ([]string, error) {
			return nil, errors.New("lookup failed")
		}
		r := m.RunOnce(context.Background())
		if r.Status != StatusFail || !strings.Contains(r.Diagnosis, "Host OS resolver") {
			t.Errorf("got %s: %s", r.Status, r.Diagnosis)
		}
	})

	t.Run("Docker failure while host healthy", func(t *testing.T) {
		m, _, _ := newTestMonitor(t, "nameserver 1.1.1.1\n", "")
		m.dockerProber = &mockDockerProber{
			ephemeralFunc: func(_ context.Context, _ docker.EphemeralProbeOptions) (docker.ProbeResult, error) {
				return docker.ProbeResult{Mode: "ephemeral", Image: "busybox:latest"}, errors.New("nslookup failed")
			},
		}
		r := m.RunOnce(context.Background())
		if r.Status != StatusFail || !strings.Contains(r.Diagnosis, "Docker daemon or in-container DNS") {
			t.Errorf("got %s: %s", r.Status, r.Diagnosis)
		}
	})

	t.Run("Local LAN failure while internet healthy", func(t *testing.T) {
		m, _, _ := newTestMonitor(t, "nameserver 1.1.1.1\n", "")
		m.cfg.MonitorLocalHosts = []string{"192.168.1.1"}
		m.dialFunc = func(_ context.Context, _, addr string) (net.Conn, error) {
			if strings.HasPrefix(addr, "192.168.1.1:") {
				return nil, errors.New("no route to host")
			}
			return noopConn{}, nil
		}
		r := m.RunOnce(context.Background())
		if r.Status != StatusFail || !strings.Contains(r.Diagnosis, "Local/LAN") {
			t.Errorf("got %s: %s", r.Status, r.Diagnosis)
		}
	})
}

func TestMonitor_LocalHostTCPResetCountsAsReachable(t *testing.T) {
	m, _, _ := newTestMonitor(t, "nameserver 1.1.1.1\n", "")
	m.cfg.MonitorLocalHosts = []string{"192.168.1.1", "router.lan", "192.168.1.2:8080"}
	m.dialFunc = func(_ context.Context, _, addr string) (net.Conn, error) {
		if strings.HasPrefix(addr, "192.168.1.1:") {
			return nil, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
		}
		return noopConn{}, nil
	}

	r := m.RunOnce(context.Background())
	if r.Status != StatusOK {
		t.Fatalf("expected ok, got %s: %s", r.Status, r.Diagnosis)
	}
}

func TestMonitor_DockerModes(t *testing.T) {
	t.Run("exec mode uses configured container", func(t *testing.T) {
		m, _, _ := newTestMonitor(t, "nameserver 1.1.1.1\n", "")
		m.cfg.MonitorDockerContainer = "my-app"
		calledExec := false
		m.dockerProber = &mockDockerProber{
			execFunc: func(_ context.Context, name, domain string) (docker.ProbeResult, error) {
				calledExec = true
				if name != "my-app" || domain != "cloudflare.com" {
					t.Errorf("unexpected exec args: %q %q", name, domain)
				}
				return docker.ProbeResult{Mode: "exec", Container: name, Nameservers: []string{"127.0.0.11"}}, nil
			},
		}
		r := m.RunOnce(context.Background())
		if !calledExec {
			t.Fatal("expected ExecDNSProbe to be called")
		}
		if r.Status != StatusOK {
			t.Fatalf("got %s: %s", r.Status, r.Diagnosis)
		}
	})

	t.Run("ephemeral skipped cleanly when no cached image", func(t *testing.T) {
		m, _, _ := newTestMonitor(t, "nameserver 1.1.1.1\n", "")
		m.dockerProber = &mockDockerProber{
			ephemeralFunc: func(_ context.Context, opts docker.EphemeralProbeOptions) (docker.ProbeResult, error) {
				if opts.AllowPull {
					t.Error("expected AllowPull=false by default")
				}
				return docker.ProbeResult{Mode: "ephemeral", Skipped: true, SkipReason: "no cached image"}, nil
			},
		}
		r := m.RunOnce(context.Background())
		if r.Status != StatusOK {
			t.Fatalf("skipped probe should not fail monitor, got %s: %s", r.Status, r.Diagnosis)
		}
		if r.Summary.Skip != 1 {
			t.Errorf("expected 1 skipped check, got %d", r.Summary.Skip)
		}
	})
}

func TestMonitor_RunPeriodicAndCancel(t *testing.T) {
	m, _, _ := newTestMonitor(t, "nameserver 1.1.1.1\n", "")
	m.cfg.MonitorInterval = 25 * time.Millisecond

	var calls atomic.Int32
	m.httpGetFunc = func(_ context.Context, _ string) (int, error) {
		calls.Add(1)
		return 200, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()

	// Wait for at least 2 runs (initial + 1 tick).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if calls.Load() >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Monitor.Run did not stop after context cancellation")
	}

	if calls.Load() < 2 {
		t.Fatalf("expected at least 2 periodic runs, got %d", calls.Load())
	}
	if _, ok := m.Latest(); !ok {
		t.Fatal("expected Latest() to return a report")
	}
}
