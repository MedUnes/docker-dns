package monitor

import (
	"fmt"
	"strings"
)

// Diagnose correlates all check results to determine the overall health status
// and a human-readable root-cause diagnosis.
func Diagnose(checks []CheckResult, settings HostDNSSettings, drift DriftInfo) (Status, string) {
	var (
		rawIPTotal, rawIPOK           int
		httpTotal, httpOK             int
		osResTotal, osResOK           int
		cfgResTotal, cfgResOK         int
		pubDNSTotal, pubDNSOK         int
		localTotal, localFail         int
		dockerTotal, dockerFail       int
		totalFail, totalWarn          int
		dockerLoopbackWarn            bool
		failedNames                   []string
	)

	for _, c := range checks {
		switch c.Status {
		case StatusFail:
			totalFail++
			failedNames = append(failedNames, c.Name)
		case StatusWarn:
			totalWarn++
		}

		switch {
		case strings.HasPrefix(c.Name, "internet_ip:"):
			rawIPTotal++
			if c.Status == StatusOK {
				rawIPOK++
			}
		case c.Name == "internet_http":
			httpTotal++
			if c.Status == StatusOK {
				httpOK++
			}
		case strings.HasPrefix(c.Name, "os_resolver:"):
			osResTotal++
			if c.Status == StatusOK {
				osResOK++
			}
		case strings.HasPrefix(c.Name, "configured_resolver:"):
			cfgResTotal++
			if c.Status == StatusOK {
				cfgResOK++
			}
		case strings.HasPrefix(c.Name, "public_dns:"):
			pubDNSTotal++
			if c.Status == StatusOK {
				pubDNSOK++
			}
		case c.Category == "local":
			localTotal++
			if c.Status == StatusFail {
				localFail++
			}
		case c.Category == "docker":
			dockerTotal++
			if c.Status == StatusFail {
				dockerFail++
			}
		case c.Name == "docker_loopback_dns" && c.Status == StatusWarn:
			dockerLoopbackWarn = true
		}
	}

	if totalFail > 0 {
		// 1. Raw public IP connectivity completely down -> WAN / upstream outage.
		if rawIPTotal > 0 && rawIPOK == 0 {
			return StatusFail, "WAN/internet outage: all raw public IP checks failed"
		}

		// 2. Raw IP or HTTP works, but all direct DNS (configured + public) fails -> port 53 blocked/filtered.
		directDNSTotal := cfgResTotal + pubDNSTotal
		directDNSOK := cfgResOK + pubDNSOK
		if (rawIPOK > 0 || httpOK > 0) && directDNSTotal > 0 && directDNSOK == 0 {
			return StatusFail, "DNS port 53 appears blocked or filtered while raw internet connectivity is available"
		}

		// 3. Public DNS works, but configured fallback resolvers all failed.
		if pubDNSOK > 0 && cfgResTotal > 0 && cfgResOK == 0 {
			return StatusFail, "All configured upstream resolvers failed while public DNS is reachable"
		}

		// 4. Direct DNS works, but host OS resolver (NSS / resolv.conf) failed.
		if directDNSOK > 0 && osResTotal > 0 && osResOK == 0 {
			return StatusFail, "Host OS resolver (/etc/resolv.conf) is failing while direct DNS queries succeed"
		}

		// 5. Docker checks failed while host internet & DNS are healthy.
		hostHealthy := (rawIPTotal == 0 || rawIPOK > 0) && (osResTotal == 0 || osResOK > 0)
		if hostHealthy && dockerTotal > 0 && dockerFail > 0 && localFail == 0 {
			return StatusFail, "Docker daemon or in-container DNS/NAT failure while host connectivity is healthy"
		}

		// 6. Local/LAN hosts failed while internet & DNS are healthy.
		if hostHealthy && localTotal > 0 && localFail > 0 && dockerFail == 0 {
			return StatusFail, "Local/LAN host connectivity failure while internet and DNS are healthy"
		}

		// 7. Partial / mixed failure.
		return StatusFail, fmt.Sprintf("Partial connectivity/DNS failure (%d failed: %s)", totalFail, strings.Join(failedNames, ", "))
	}

	if totalWarn > 0 {
		var reasons []string
		if drift.Detected {
			reasons = append(reasons, "DNS config drift ("+drift.Summary+")")
		}
		if dockerLoopbackWarn {
			reasons = append(reasons, "host resolv.conf is loopback-only without explicit daemon.json dns")
		}
		if len(reasons) == 0 {
			return StatusWarn, fmt.Sprintf("Connectivity healthy with %d warning(s)", totalWarn)
		}
		return StatusWarn, "Healthy with warnings: " + strings.Join(reasons, "; ")
	}

	return StatusOK, "All connectivity and DNS checks passed"
}
