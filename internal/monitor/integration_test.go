//go:build integration

package monitor

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/medunes/docker-dns/internal/config"
	"github.com/medunes/docker-dns/internal/docker"
)

func TestMonitor_LiveDockerDaemon(t *testing.T) {
	dc, err := docker.NewClient("")
	if err != nil {
		t.Fatalf("create docker client: %v", err)
	}
	defer dc.Close()

	cfg := &config.Config{
		ListenIP:                 "127.0.0.153",
		TLDs:                     []string{"docker"},
		TTL:                      300 * time.Second,
		Resolvers:                []string{"8.8.8.8", "1.1.1.1"},
		LogLevel:                 "info",
		DockerTimeout:            5 * time.Second,
		ForwardTimeout:           2 * time.Second,
		MonitorEnabled:           true,
		MonitorInterval:          10 * time.Minute,
		MonitorTimeout:           5 * time.Second,
		MonitorInternetDomains:   []string{"cloudflare.com", "google.com"},
		MonitorInternetIPs:       []string{"1.1.1.1", "8.8.8.8"},
		MonitorPublicDNS:         []string{"1.1.1.1", "8.8.8.8"},
		MonitorHTTPURL:           "https://cloudflare.com/cdn-cgi/trace",
		MonitorDockerProbe:       true,
		MonitorDockerProbeImages: []string{"busybox:latest", "alpine:latest"},
		MonitorDockerPull:        false,
	}

	m := New(cfg, dc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	report := m.RunOnce(context.Background())

	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	t.Logf("live monitor report:\n%s", string(raw))

	if report.Status == StatusFail {
		t.Fatalf("live monitor failed: %s", report.Diagnosis)
	}
}
