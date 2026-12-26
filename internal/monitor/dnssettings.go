package monitor

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
)

const (
	defaultResolvConfPath   = "/etc/resolv.conf"
	defaultDockerDaemonPath = "/etc/docker/daemon.json"
)

type dockerDaemonFile struct {
	DNS       []string `json:"dns"`
	DNSSearch []string `json:"dns-search"`
	DNSOpts   []string `json:"dns-opts"`
}

// InspectHostDNS reads host /etc/resolv.conf and /etc/docker/daemon.json
// (when present) and returns a deterministic fingerprinted snapshot.
func InspectHostDNS(resolvPath, dockerDaemonPath string) (HostDNSSettings, error) {
	settings := HostDNSSettings{
		ResolvConfPath:   resolvPath,
		DockerDaemonPath: dockerDaemonPath,
	}

	if err := parseResolvConf(resolvPath, &settings); err != nil {
		return settings, err
	}

	settings.LoopbackOnly = isLoopbackOnly(settings.Nameservers)

	if err := parseDockerDaemonJSON(dockerDaemonPath, &settings); err != nil {
		// daemon.json is optional; only surface parse/read errors if the file exists.
		return settings, err
	}

	settings.Fingerprint = computeDNSFingerprint(settings)
	return settings, nil
}

func parseResolvConf(path string, out *HostDNSSettings) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		// Strip trailing inline comments.
		if idx := strings.IndexAny(line, "#;"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "nameserver":
			out.Nameservers = append(out.Nameservers, fields[1])
		case "search", "domain":
			out.SearchDomains = append(out.SearchDomains, fields[1:]...)
		case "options":
			out.Options = append(out.Options, fields[1:]...)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scanning %s: %w", path, err)
	}
	return nil
}

func parseDockerDaemonJSON(path string, out *HostDNSSettings) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return nil
		}
		return fmt.Errorf("reading %s: %w", path, err)
	}

	out.DockerDaemonFound = true
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}

	var parsed dockerDaemonFile
	if err := json.Unmarshal(data, &parsed); err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}
	out.DockerDNS = parsed.DNS
	out.DockerDNSSearch = parsed.DNSSearch
	out.DockerDNSOpts = parsed.DNSOpts
	return nil
}

func isLoopbackOnly(nameservers []string) bool {
	if len(nameservers) == 0 {
		return false
	}
	for _, ns := range nameservers {
		ip := net.ParseIP(ns)
		if ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	return true
}

func computeDNSFingerprint(s HostDNSSettings) string {
	// Hash only the effective DNS configuration fields (order matters for nameservers).
	payload := struct {
		Nameservers     []string `json:"nameservers"`
		SearchDomains   []string `json:"search_domains"`
		Options         []string `json:"options"`
		DockerDNS       []string `json:"docker_dns"`
		DockerDNSSearch []string `json:"docker_dns_search"`
		DockerDNSOpts   []string `json:"docker_dns_opts"`
	}{
		Nameservers:     s.Nameservers,
		SearchDomains:   s.SearchDomains,
		Options:         s.Options,
		DockerDNS:       s.DockerDNS,
		DockerDNSSearch: s.DockerDNSSearch,
		DockerDNSOpts:   s.DockerDNSOpts,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8]) // 16 hex chars: compact yet collision-resistant
}

func diffDNSSettings(prev, curr HostDNSSettings) string {
	var changes []string
	if !slicesEqual(prev.Nameservers, curr.Nameservers) {
		changes = append(changes, fmt.Sprintf("resolv.conf nameservers %v -> %v", prev.Nameservers, curr.Nameservers))
	}
	if !slicesEqual(prev.SearchDomains, curr.SearchDomains) {
		changes = append(changes, fmt.Sprintf("resolv.conf search %v -> %v", prev.SearchDomains, curr.SearchDomains))
	}
	if !slicesEqual(prev.Options, curr.Options) {
		changes = append(changes, fmt.Sprintf("resolv.conf options %v -> %v", prev.Options, curr.Options))
	}
	if !slicesEqual(prev.DockerDNS, curr.DockerDNS) {
		changes = append(changes, fmt.Sprintf("daemon.json dns %v -> %v", prev.DockerDNS, curr.DockerDNS))
	}
	if !slicesEqual(prev.DockerDNSSearch, curr.DockerDNSSearch) {
		changes = append(changes, fmt.Sprintf("daemon.json dns-search %v -> %v", prev.DockerDNSSearch, curr.DockerDNSSearch))
	}
	if !slicesEqual(prev.DockerDNSOpts, curr.DockerDNSOpts) {
		changes = append(changes, fmt.Sprintf("daemon.json dns-opts %v -> %v", prev.DockerDNSOpts, curr.DockerDNSOpts))
	}
	if len(changes) == 0 {
		return "DNS configuration fingerprint changed"
	}
	return strings.Join(changes, "; ")
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
