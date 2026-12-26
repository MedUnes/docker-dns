package monitor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/medunes/docker-dns/internal/config"
	"github.com/medunes/docker-dns/internal/docker"
	"github.com/miekg/dns"
)

// Monitor periodically checks host/Docker DNS configuration and connectivity
// across Local/LAN, Internet, configured resolvers, public DNS, and Docker.
type Monitor struct {
	cfg          *config.Config
	dockerProber docker.MonitorClient
	log          *slog.Logger

	resolvConfPath   string
	dockerDaemonPath string

	// Injectable probe functions (default to real network calls; overridden in tests).
	dialFunc     func(ctx context.Context, network, address string) (net.Conn, error)
	osLookupFunc func(ctx context.Context, host string) ([]string, error)
	dnsQueryFunc func(ctx context.Context, serverAddr, domain string) ([]string, error)
	httpGetFunc  func(ctx context.Context, url string) (int, error)
	nowFunc      func() time.Time

	runMu        sync.Mutex
	stateMu      sync.RWMutex
	hasReport    bool
	lastReport   Report
	hasBaseline  bool
	prevSettings HostDNSSettings
	stats        Stats
}

// New constructs a Monitor with production network/filesystem probes.
func New(cfg *config.Config, dockerProber docker.MonitorClient, log *slog.Logger) *Monitor {
	if log == nil {
		log = slog.Default()
	}
	timeout := cfg.MonitorTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	httpClient := &http.Client{
		Timeout: timeout,
	}

	m := &Monitor{
		cfg:              cfg,
		dockerProber:     dockerProber,
		log:              log,
		resolvConfPath:   defaultResolvConfPath,
		dockerDaemonPath: defaultDockerDaemonPath,
		nowFunc:          time.Now,
	}

	m.dialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		d := &net.Dialer{Timeout: timeout}
		return d.DialContext(ctx, network, address)
	}
	m.osLookupFunc = func(ctx context.Context, host string) ([]string, error) {
		return net.DefaultResolver.LookupHost(ctx, host)
	}
	m.dnsQueryFunc = func(ctx context.Context, serverAddr, domain string) ([]string, error) {
		return defaultDNSQuery(ctx, serverAddr, domain, timeout)
	}
	m.httpGetFunc = func(ctx context.Context, url string) (int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return 0, err
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, nil
	}

	return m
}

// Run executes an initial connectivity check and then repeats on cfg.MonitorInterval
// until ctx is cancelled.
func (m *Monitor) Run(ctx context.Context) {
	interval := m.cfg.MonitorInterval
	if interval <= 0 {
		interval = 10 * time.Minute
	}

	m.log.Info("starting connectivity monitor",
		"interval", interval.String(),
		"timeout", m.cfg.MonitorTimeout.String(),
		"docker_probe", m.cfg.MonitorDockerProbe,
	)

	// Run an immediate initial check so /monitor and /health have fresh data right away.
	m.RunOnce(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			m.log.Info("connectivity monitor stopped")
			return
		case <-ticker.C:
			m.RunOnce(ctx)
		}
	}
}

// RunOnce executes a full suite of DNS & connectivity checks synchronously.
// Concurrent calls are serialized so periodic ticks and on-demand HTTP triggers
// never overlap.
func (m *Monitor) RunOnce(ctx context.Context) Report {
	m.runMu.Lock()
	defer m.runMu.Unlock()

	started := m.nowFunc()
	var checks []CheckResult

	// 1. Inspect host /etc/resolv.conf & /etc/docker/daemon.json + drift detection.
	settings, dnsChecks, drift := m.checkHostDNS()
	checks = append(checks, dnsChecks...)

	// 2. Local / LAN hosts (if configured).
	for _, host := range m.cfg.MonitorLocalHosts {
		checks = append(checks, m.checkLocalHost(ctx, host))
	}

	// 3. Raw public IP connectivity (WAN reachability independent of DNS).
	for _, ip := range m.cfg.MonitorInternetIPs {
		checks = append(checks, m.checkInternetIP(ctx, ip))
	}

	// 4. Host OS resolver checks (NSS / /etc/resolv.conf).
	for _, domain := range m.cfg.MonitorInternetDomains {
		checks = append(checks, m.checkOSResolver(ctx, domain))
	}

	queryDomain := "cloudflare.com"
	if len(m.cfg.MonitorInternetDomains) > 0 {
		queryDomain = m.cfg.MonitorInternetDomains[0]
	}

	// 5. Direct queries against configured fallback resolvers.
	for _, resolver := range m.cfg.Resolvers {
		checks = append(checks, m.checkDirectDNS(ctx, "configured_resolver:"+resolver, resolver, queryDomain))
	}

	// 6. Direct queries against public DNS servers for root-cause comparison.
	for _, pubDNS := range m.cfg.MonitorPublicDNS {
		checks = append(checks, m.checkDirectDNS(ctx, "public_dns:"+pubDNS, pubDNS, queryDomain))
	}

	// 7. Optional HTTP(S) application-layer reachability.
	if m.cfg.MonitorHTTPURL != "" {
		checks = append(checks, m.checkHTTP(ctx, m.cfg.MonitorHTTPURL))
	}

	// 8. Docker daemon ping & optional in-container DNS probe.
	checks = append(checks, m.checkDocker(ctx, queryDomain)...)

	// Build summary and root-cause diagnosis.
	summary := summarizeChecks(checks)
	status, diagnosis := Diagnose(checks, settings, drift)

	report := Report{
		Timestamp:   started.UTC(),
		DurationMs:  m.nowFunc().Sub(started).Milliseconds(),
		Status:      status,
		Diagnosis:   diagnosis,
		DNSSettings: settings,
		Drift:       drift,
		Summary:     summary,
		Checks:      checks,
	}

	m.recordReport(report)
	m.logReport(report)
	return report
}

// Latest returns the most recent completed Report, or false if none has run yet.
func (m *Monitor) Latest() (Report, bool) {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	if !m.hasReport {
		return Report{}, false
	}
	return m.lastReport, true
}

// Stats returns a snapshot of aggregate monitor counters for /metrics.
func (m *Monitor) Stats() Stats {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return m.stats
}

func (m *Monitor) recordReport(r Report) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()

	m.hasReport = true
	m.lastReport = r
	m.stats.RunsTotal++
	m.stats.LastStatus = r.Status
	m.stats.LastRunUnix = r.Timestamp.Unix()
	switch r.Status {
	case StatusFail:
		m.stats.FailuresTotal++
	case StatusWarn:
		m.stats.WarningsTotal++
	}
	if r.Drift.Detected {
		m.stats.DNSDriftTotal++
	}
}

func (m *Monitor) logReport(r Report) {
	attrs := []any{
		"status", string(r.Status),
		"diagnosis", r.Diagnosis,
		"ok", r.Summary.OK,
		"warn", r.Summary.Warn,
		"fail", r.Summary.Fail,
		"skip", r.Summary.Skip,
		"duration_ms", r.DurationMs,
		"dns_fingerprint", r.DNSSettings.Fingerprint,
		"dns_drift", r.Drift.Detected,
	}
	switch r.Status {
	case StatusFail:
		m.log.Error("connectivity monitor check failed", attrs...)
	case StatusWarn:
		m.log.Warn("connectivity monitor check completed with warnings", attrs...)
	default:
		m.log.Info("connectivity monitor check passed", attrs...)
	}
}

func (m *Monitor) checkHostDNS() (HostDNSSettings, []CheckResult, DriftInfo) {
	start := m.nowFunc()
	settings, err := InspectHostDNS(m.resolvConfPath, m.dockerDaemonPath)
	elapsed := m.nowFunc().Sub(start).Milliseconds()

	var checks []CheckResult
	if err != nil {
		checks = append(checks, CheckResult{
			Name:       "host_resolv_conf",
			Category:   "dns_config",
			Status:     StatusFail,
			Target:     m.resolvConfPath,
			Message:    err.Error(),
			DurationMs: elapsed,
		})
		return settings, checks, DriftInfo{}
	}

	if len(settings.Nameservers) == 0 {
		checks = append(checks, CheckResult{
			Name:       "host_resolv_conf",
			Category:   "dns_config",
			Status:     StatusWarn,
			Target:     m.resolvConfPath,
			Message:    "no nameservers found in resolv.conf",
			DurationMs: elapsed,
		})
	} else {
		checks = append(checks, CheckResult{
			Name:       "host_resolv_conf",
			Category:   "dns_config",
			Status:     StatusOK,
			Target:     m.resolvConfPath,
			Message:    fmt.Sprintf("nameservers: %s", strings.Join(settings.Nameservers, ", ")),
			DurationMs: elapsed,
		})
	}

	// Warn when host /etc/resolv.conf is loopback-only and daemon.json has no explicit "dns".
	if settings.LoopbackOnly && len(settings.DockerDNS) == 0 {
		checks = append(checks, CheckResult{
			Name:     "docker_loopback_dns",
			Category: "dns_config",
			Status:   StatusWarn,
			Target:   m.dockerDaemonPath,
			Message:  "host resolv.conf is loopback-only without explicit \"dns\" in daemon.json; Docker containers fall back to 8.8.8.8/8.8.4.4",
		})
	} else {
		msg := "host/Docker DNS configuration has non-loopback nameservers or explicit daemon.json dns"
		if len(settings.DockerDNS) > 0 {
			msg = fmt.Sprintf("daemon.json configures explicit dns: %s", strings.Join(settings.DockerDNS, ", "))
		}
		checks = append(checks, CheckResult{
			Name:     "docker_loopback_dns",
			Category: "dns_config",
			Status:   StatusOK,
			Target:   m.dockerDaemonPath,
			Message:  msg,
		})
	}

	// Drift detection against previous snapshot.
	m.stateMu.Lock()
	var drift DriftInfo
	drift.CurrentFingerprint = settings.Fingerprint
	if !m.hasBaseline {
		m.hasBaseline = true
		m.prevSettings = settings
		drift.BaselineEstablished = true
		drift.Summary = "baseline established"
		checks = append(checks, CheckResult{
			Name:     "dns_config_drift",
			Category: "dns_config",
			Status:   StatusOK,
			Message:  fmt.Sprintf("DNS settings baseline established (%s)", settings.Fingerprint),
		})
	} else if m.prevSettings.Fingerprint != settings.Fingerprint {
		drift.Detected = true
		drift.PreviousFingerprint = m.prevSettings.Fingerprint
		drift.Summary = diffDNSSettings(m.prevSettings, settings)
		m.prevSettings = settings
		checks = append(checks, CheckResult{
			Name:     "dns_config_drift",
			Category: "dns_config",
			Status:   StatusWarn,
			Message:  "DNS configuration changed: " + drift.Summary,
		})
	} else {
		drift.PreviousFingerprint = m.prevSettings.Fingerprint
		drift.Summary = "unchanged"
		checks = append(checks, CheckResult{
			Name:     "dns_config_drift",
			Category: "dns_config",
			Status:   StatusOK,
			Message:  fmt.Sprintf("DNS settings unchanged (%s)", settings.Fingerprint),
		})
	}
	m.stateMu.Unlock()

	return settings, checks, drift
}

func (m *Monitor) checkLocalHost(ctx context.Context, target string) CheckResult {
	start := m.nowFunc()
	res := CheckResult{
		Name:     "local:" + target,
		Category: "local",
		Target:   target,
	}

	checkCtx, cancel := context.WithTimeout(ctx, m.checkTimeout())
	defer cancel()

	// Explicit host:port target -> direct TCP connect.
	if _, _, err := net.SplitHostPort(target); err == nil {
		conn, err := m.dialFunc(checkCtx, "tcp", target)
		res.DurationMs = m.nowFunc().Sub(start).Milliseconds()
		if err != nil {
			res.Status = StatusFail
			res.Message = fmt.Sprintf("TCP connect to %s failed: %v", target, err)
			return res
		}
		_ = conn.Close()
		res.Status = StatusOK
		res.Message = fmt.Sprintf("TCP connected to %s", target)
		return res
	}

	probeIP := target
	if net.ParseIP(target) == nil {
		// Hostname: resolve via OS NSS first.
		addrs, err := m.osLookupFunc(checkCtx, target)
		if err != nil || len(addrs) == 0 {
			res.DurationMs = m.nowFunc().Sub(start).Milliseconds()
			res.Status = StatusFail
			if err != nil {
				res.Message = fmt.Sprintf("local hostname resolution failed: %v", err)
			} else {
				res.Message = "local hostname resolved to no addresses"
			}
			return res
		}
		probeIP = addrs[0]
	}

	// Probe common LAN service ports; TCP connect OR ECONNREFUSED proves L3 host reachability
	// without requiring raw ICMP/CAP_NET_RAW privileges.
	ports := []string{"53", "443", "80"}
	var lastErr error
	for _, port := range ports {
		addr := net.JoinHostPort(probeIP, port)
		conn, err := m.dialFunc(checkCtx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
			res.DurationMs = m.nowFunc().Sub(start).Milliseconds()
			res.Status = StatusOK
			res.Message = fmt.Sprintf("reachable at %s", addr)
			return res
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			res.DurationMs = m.nowFunc().Sub(start).Milliseconds()
			res.Status = StatusOK
			res.Message = fmt.Sprintf("host reachable on LAN (TCP RST from %s)", addr)
			return res
		}
		lastErr = err
	}

	res.DurationMs = m.nowFunc().Sub(start).Milliseconds()
	res.Status = StatusFail
	res.Message = fmt.Sprintf("unreachable (%s): %v", probeIP, lastErr)
	return res
}

func (m *Monitor) checkInternetIP(ctx context.Context, target string) CheckResult {
	start := m.nowFunc()
	res := CheckResult{
		Name:     "internet_ip:" + target,
		Category: "internet",
		Target:   target,
	}

	checkCtx, cancel := context.WithTimeout(ctx, m.checkTimeout())
	defer cancel()

	var addrs []string
	if _, _, err := net.SplitHostPort(target); err == nil {
		addrs = []string{target}
	} else {
		addrs = []string{
			net.JoinHostPort(target, "443"),
			net.JoinHostPort(target, "53"),
		}
	}

	var lastErr error
	for _, addr := range addrs {
		conn, err := m.dialFunc(checkCtx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
			res.DurationMs = m.nowFunc().Sub(start).Milliseconds()
			res.Status = StatusOK
			res.Message = fmt.Sprintf("TCP reachable at %s", addr)
			return res
		}
		lastErr = err
	}

	res.DurationMs = m.nowFunc().Sub(start).Milliseconds()
	res.Status = StatusFail
	res.Message = fmt.Sprintf("raw IP unreachable: %v", lastErr)
	return res
}

func (m *Monitor) checkOSResolver(ctx context.Context, domain string) CheckResult {
	start := m.nowFunc()
	res := CheckResult{
		Name:     "os_resolver:" + domain,
		Category: "resolver",
		Target:   domain,
	}

	checkCtx, cancel := context.WithTimeout(ctx, m.checkTimeout())
	defer cancel()

	addrs, err := m.osLookupFunc(checkCtx, domain)
	res.DurationMs = m.nowFunc().Sub(start).Milliseconds()
	if err != nil {
		res.Status = StatusFail
		res.Message = fmt.Sprintf("OS lookup failed: %v", err)
		return res
	}
	if len(addrs) == 0 {
		res.Status = StatusFail
		res.Message = "OS lookup returned no addresses"
		return res
	}

	res.Status = StatusOK
	res.Message = fmt.Sprintf("resolved to %s", strings.Join(addrs, ", "))
	return res
}

func (m *Monitor) checkDirectDNS(ctx context.Context, name, server, domain string) CheckResult {
	start := m.nowFunc()
	res := CheckResult{
		Name:     name,
		Category: "resolver",
		Target:   server,
	}

	addr := server
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, "53")
	}

	checkCtx, cancel := context.WithTimeout(ctx, m.checkTimeout())
	defer cancel()

	answers, err := m.dnsQueryFunc(checkCtx, addr, domain)
	res.DurationMs = m.nowFunc().Sub(start).Milliseconds()
	if err != nil {
		res.Status = StatusFail
		res.Message = fmt.Sprintf("query %s @%s failed: %v", domain, addr, err)
		return res
	}
	if len(answers) == 0 {
		res.Status = StatusFail
		res.Message = fmt.Sprintf("query %s @%s returned no A answers", domain, addr)
		return res
	}

	res.Status = StatusOK
	res.Message = fmt.Sprintf("%s -> %s", domain, strings.Join(answers, ", "))
	return res
}

func (m *Monitor) checkHTTP(ctx context.Context, url string) CheckResult {
	start := m.nowFunc()
	res := CheckResult{
		Name:     "internet_http",
		Category: "internet",
		Target:   url,
	}

	checkCtx, cancel := context.WithTimeout(ctx, m.checkTimeout())
	defer cancel()

	statusCode, err := m.httpGetFunc(checkCtx, url)
	res.DurationMs = m.nowFunc().Sub(start).Milliseconds()
	if err != nil {
		res.Status = StatusFail
		res.Message = fmt.Sprintf("HTTP GET failed: %v", err)
		return res
	}
	if statusCode < 200 || statusCode >= 400 {
		res.Status = StatusFail
		res.Message = fmt.Sprintf("HTTP GET returned unexpected status %d", statusCode)
		return res
	}

	res.Status = StatusOK
	res.Message = fmt.Sprintf("HTTP %d OK", statusCode)
	return res
}

func (m *Monitor) checkDocker(ctx context.Context, domain string) []CheckResult {
	if m.dockerProber == nil {
		return []CheckResult{{
			Name:     "docker_daemon",
			Category: "docker",
			Status:   StatusSkip,
			Message:  "docker monitor client unavailable",
		}}
	}

	var results []CheckResult

	// 1. Docker daemon API ping.
	start := m.nowFunc()
	pingCtx, pingCancel := context.WithTimeout(ctx, m.dockerTimeout())
	apiVer, err := m.dockerProber.Ping(pingCtx)
	pingCancel()

	if err != nil {
		results = append(results, CheckResult{
			Name:       "docker_daemon",
			Category:   "docker",
			Status:     StatusFail,
			Message:    err.Error(),
			DurationMs: m.nowFunc().Sub(start).Milliseconds(),
		})
		return results
	}

	results = append(results, CheckResult{
		Name:       "docker_daemon",
		Category:   "docker",
		Status:     StatusOK,
		Message:    fmt.Sprintf("daemon reachable (API v%s)", apiVer),
		DurationMs: m.nowFunc().Sub(start).Milliseconds(),
	})

	// 2. Optional in-container DNS probe.
	if !m.cfg.MonitorDockerProbe {
		results = append(results, CheckResult{
			Name:     "docker_container_dns",
			Category: "docker",
			Status:   StatusSkip,
			Message:  "in-container Docker DNS probe disabled",
		})
		return results
	}

	probeStart := m.nowFunc()
	probeTimeout := m.dockerTimeout() * 2
	if probeTimeout < 10*time.Second {
		probeTimeout = 10 * time.Second
	}
	if m.cfg.MonitorDockerPull && probeTimeout < 60*time.Second {
		probeTimeout = 60 * time.Second
	}
	probeCtx, probeCancel := context.WithTimeout(ctx, probeTimeout)
	defer probeCancel()

	var (
		probeRes docker.ProbeResult
		probeErr error
		target   string
	)
	if m.cfg.MonitorDockerContainer != "" {
		target = m.cfg.MonitorDockerContainer
		probeRes, probeErr = m.dockerProber.ExecDNSProbe(probeCtx, m.cfg.MonitorDockerContainer, domain)
	} else {
		target = strings.Join(m.cfg.MonitorDockerProbeImages, ",")
		probeRes, probeErr = m.dockerProber.RunEphemeralDNSProbe(probeCtx, docker.EphemeralProbeOptions{
			Images:    m.cfg.MonitorDockerProbeImages,
			Network:   m.cfg.MonitorDockerNetwork,
			Domain:    domain,
			AllowPull: m.cfg.MonitorDockerPull,
		})
	}

	probeCheck := CheckResult{
		Name:       "docker_container_dns",
		Category:   "docker",
		Target:     target,
		Details:    probeRes,
		DurationMs: m.nowFunc().Sub(probeStart).Milliseconds(),
	}

	switch {
	case probeErr != nil:
		probeCheck.Status = StatusFail
		probeCheck.Message = probeErr.Error()
	case probeRes.Skipped:
		probeCheck.Status = StatusSkip
		probeCheck.Message = probeRes.SkipReason
	default:
		probeCheck.Status = StatusOK
		label := probeRes.Container
		if probeRes.Mode == "ephemeral" {
			label = probeRes.Image
			if probeRes.Network != "" {
				label += " on network " + probeRes.Network
			}
		}
		nsInfo := ""
		if len(probeRes.Nameservers) > 0 {
			nsInfo = fmt.Sprintf(" (container nameservers: %s)", strings.Join(probeRes.Nameservers, ", "))
		}
		probeCheck.Message = fmt.Sprintf("resolved %s inside %s%s", domain, label, nsInfo)
	}

	results = append(results, probeCheck)
	return results
}

func (m *Monitor) checkTimeout() time.Duration {
	if m.cfg.MonitorTimeout > 0 {
		return m.cfg.MonitorTimeout
	}
	return 5 * time.Second
}

func (m *Monitor) dockerTimeout() time.Duration {
	if m.cfg.DockerTimeout > 0 {
		return m.cfg.DockerTimeout
	}
	return 5 * time.Second
}

func defaultDNSQuery(ctx context.Context, serverAddr, domain string, timeout time.Duration) ([]string, error) {
	msg := new(dns.Msg)
	msg.SetQuestion(dns.Fqdn(domain), dns.TypeA)
	msg.RecursionDesired = true

	client := &dns.Client{Timeout: timeout}
	resp, _, err := client.ExchangeContext(ctx, msg, serverAddr)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, fmt.Errorf("empty DNS response")
	}
	if resp.Rcode != dns.RcodeSuccess {
		return nil, fmt.Errorf("DNS rcode %s", dns.RcodeToString[resp.Rcode])
	}

	var ips []string
	for _, ans := range resp.Answer {
		if a, ok := ans.(*dns.A); ok {
			ips = append(ips, a.A.String())
		}
	}
	return ips, nil
}

func summarizeChecks(checks []CheckResult) Summary {
	s := Summary{Total: len(checks)}
	for _, c := range checks {
		switch c.Status {
		case StatusOK:
			s.OK++
		case StatusWarn:
			s.Warn++
		case StatusFail:
			s.Fail++
		case StatusSkip:
			s.Skip++
		}
	}
	return s
}
