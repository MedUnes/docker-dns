// Package monitor periodically inspects host/Docker DNS settings and verifies
// Local/LAN, Internet, resolver, and Docker connectivity, producing structured
// reports with root-cause diagnosis and DNS configuration drift detection.
package monitor

import "time"

// Status represents the outcome of an individual check or an overall report.
type Status string

const (
	StatusOK   Status = "ok"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
	StatusSkip Status = "skip"
)

// CheckResult captures the outcome of a single connectivity or configuration check.
type CheckResult struct {
	Name       string `json:"name"`
	Category   string `json:"category"` // "dns_config", "local", "internet", "resolver", "docker"
	Status     Status `json:"status"`
	Target     string `json:"target,omitempty"`
	Message    string `json:"message"`
	Details    any    `json:"details,omitempty"`
	DurationMs int64  `json:"duration_ms"`
}

// HostDNSSettings captures the host and Docker daemon DNS configuration snapshot.
type HostDNSSettings struct {
	ResolvConfPath    string   `json:"resolv_conf_path"`
	Nameservers       []string `json:"nameservers"`
	SearchDomains     []string `json:"search_domains,omitempty"`
	Options           []string `json:"options,omitempty"`
	LoopbackOnly      bool     `json:"loopback_only"`
	DockerDaemonPath  string   `json:"docker_daemon_path"`
	DockerDaemonFound bool     `json:"docker_daemon_found"`
	DockerDNS         []string `json:"docker_dns,omitempty"`
	DockerDNSSearch   []string `json:"docker_dns_search,omitempty"`
	DockerDNSOpts     []string `json:"docker_dns_opts,omitempty"`
	Fingerprint       string   `json:"fingerprint"`
}

// DriftInfo describes whether host/Docker DNS settings changed since the previous check.
type DriftInfo struct {
	Detected            bool   `json:"detected"`
	BaselineEstablished bool   `json:"baseline_established"`
	PreviousFingerprint string `json:"previous_fingerprint,omitempty"`
	CurrentFingerprint  string `json:"current_fingerprint"`
	Summary             string `json:"summary,omitempty"`
}

// Summary aggregates check counts by status.
type Summary struct {
	Total int `json:"total"`
	OK    int `json:"ok"`
	Warn  int `json:"warn"`
	Fail  int `json:"fail"`
	Skip  int `json:"skip"`
}

// Report is the full structured result of a single monitoring cycle.
type Report struct {
	Timestamp   time.Time       `json:"timestamp"`
	DurationMs  int64           `json:"duration_ms"`
	Status      Status          `json:"status"`
	Diagnosis   string          `json:"diagnosis"`
	DNSSettings HostDNSSettings `json:"dns_settings"`
	Drift       DriftInfo       `json:"drift"`
	Summary     Summary         `json:"summary"`
	Checks      []CheckResult   `json:"checks"`
}

// Stats holds aggregate monitor counters exposed via /metrics.
type Stats struct {
	RunsTotal     uint64 `json:"runs_total"`
	FailuresTotal uint64 `json:"failures_total"`
	WarningsTotal uint64 `json:"warnings_total"`
	DNSDriftTotal uint64 `json:"dns_drift_total"`
	LastStatus    Status `json:"last_status"`
	LastRunUnix   int64  `json:"last_run_unix"`
}
