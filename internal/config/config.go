// Package config handles CLI flag parsing, env-based config, and validation.
package config

import (
	"flag"
	"fmt"
	"net"
	"strings"
	"time"
)

// Config holds the fully-validated runtime configuration.
type Config struct {
	// ListenIP is the IP address the DNS server binds to.
	ListenIP string
	// TLDs is the list of managed top-level domains (e.g. ["docker", "local"]).
	TLDs []string
	// TTL is the cache and DNS response time-to-live.
	TTL time.Duration
	// Resolvers is the ordered list of fallback DNS resolver IPs.
	Resolvers []string
	// DockerHost overrides DOCKER_HOST when non-empty.
	DockerHost string
	// LogLevel controls verbosity: debug, info, warn, error.
	LogLevel string
	// RateLimit is the max queries per second per client IP (0 = disabled).
	RateLimit float64
	// RateBurst is the burst size for per-IP rate limiting.
	RateBurst int
	// MaxCacheSize caps the number of cache entries (0 = unlimited).
	MaxCacheSize int
	// HTTPAddr is the address of the health/metrics HTTP server ("" = disabled).
	HTTPAddr string
	// DockerTimeout is the timeout for Docker API calls.
	DockerTimeout time.Duration
	// ForwardTimeout is the per-resolver timeout for forwarded DNS queries.
	ForwardTimeout time.Duration

	// MonitorEnabled toggles the built-in periodic DNS & connectivity monitor.
	MonitorEnabled bool
	// MonitorInterval is how often the background connectivity check runs.
	MonitorInterval time.Duration
	// MonitorTimeout is the per-check timeout used by connectivity probes.
	MonitorTimeout time.Duration
	// MonitorLocalHosts is an optional list of LAN IPs or hostnames (with optional :port) to check.
	MonitorLocalHosts []string
	// MonitorInternetDomains are external domains used to verify OS and direct DNS resolution.
	MonitorInternetDomains []string
	// MonitorInternetIPs are raw public IPs (or ip:port) used to verify WAN reachability independent of DNS.
	MonitorInternetIPs []string
	// MonitorPublicDNS are public DNS server IPs (or ip:port) used as a baseline for root-cause diagnosis.
	MonitorPublicDNS []string
	// MonitorHTTPURL is an optional HTTP(S) URL probed to verify application-layer internet connectivity.
	MonitorHTTPURL string
	// MonitorDockerProbe toggles in-container DNS probing (never auto-pulls unless MonitorDockerPull is true).
	MonitorDockerProbe bool
	// MonitorDockerContainer is an optional existing running container name/ID to exec DNS probes inside.
	MonitorDockerContainer string
	// MonitorDockerNetwork is an optional Docker network name for ephemeral probe containers.
	MonitorDockerNetwork string
	// MonitorDockerProbeImages lists multi-arch probe images tried in order when using an ephemeral container.
	MonitorDockerProbeImages []string
	// MonitorDockerPull allows pulling a probe image when none of MonitorDockerProbeImages are cached locally.
	MonitorDockerPull bool

	// StatusLogSize is the maximum number of recent DNS/monitor log entries kept in memory.
	StatusLogSize int
	// StatusLogLimit is the default number of recent log entries shown on /status (overridable via ?logs=N).
	StatusLogLimit int
	// StatusRefresh is the default auto-refresh interval in seconds for /status (0 disables; overridable via ?refresh=N).
	StatusRefresh int
}

// Load parses flags and returns a validated Config.
func Load() (*Config, error) {
	var (
		listenIP          = flag.String("ip", "127.0.0.153", "IP address the DNS server listens on")
		tld               = flag.String("tld", "docker", "Comma-separated managed top-level domains for container resolution (e.g. docker,local)")
		ttl               = flag.Int("ttl", 300, "TTL in seconds for cache entries and DNS responses")
		resolvers         = flag.String("resolvers", "8.8.8.8,1.1.1.1,8.8.4.4", "Comma-separated fallback DNS resolver IPs")
		dockerHost        = flag.String("docker-host", "", "Docker host override (empty = use DOCKER_HOST env / socket default)")
		logLevel          = flag.String("log-level", "info", "Log level: debug | info | warn | error")
		rateLimit         = flag.Float64("rate-limit", 100, "Max queries/sec per client IP; 0 disables rate limiting")
		rateBurst         = flag.Int("rate-burst", 50, "Burst allowance for per-IP rate limiting")
		maxCache          = flag.Int("max-cache-size", 10_000, "Max DNS cache entries; 0 = unlimited")
		httpAddr          = flag.String("http-addr", ":8080", "Address for the health/metrics HTTP server; empty to disable")
		dockerTimeout     = flag.Duration("docker-timeout", 5*time.Second, "Timeout for Docker API calls")
		forwardTimeout    = flag.Duration("forward-timeout", 2*time.Second, "Per-resolver timeout for forwarded DNS queries")
		monitorEnabled    = flag.Bool("monitor", true, "Enable periodic DNS and connectivity monitoring")
		monitorInterval   = flag.Duration("monitor-interval", 10*time.Minute, "Interval between periodic connectivity monitor runs")
		monitorTimeout    = flag.Duration("monitor-timeout", 5*time.Second, "Per-check timeout for connectivity monitor probes")
		monitorLocalHosts = flag.String("monitor-local-hosts", "", "Comma-separated LAN IPs or internal hostnames (optional :port) to check")
		monitorDomains    = flag.String("monitor-internet-domains", "cloudflare.com,google.com", "Comma-separated external domains for OS and DNS resolution checks")
		monitorIPs        = flag.String("monitor-internet-ips", "1.1.1.1,8.8.8.8", "Comma-separated public IPs for raw internet connectivity checks")
		monitorPublicDNS  = flag.String("monitor-public-dns", "1.1.1.1,8.8.8.8", "Comma-separated public DNS servers for direct query comparison")
		monitorHTTPURL    = flag.String("monitor-http-url", "https://cloudflare.com/cdn-cgi/trace", "HTTP(S) URL for internet connectivity check; empty disables")
		monitorDockerPrb  = flag.Bool("monitor-docker-probe", true, "Enable in-container Docker DNS probe (existing container or cached probe image)")
		monitorDockerCtr  = flag.String("monitor-docker-container", "", "Existing running container name/ID to exec DNS probes inside")
		monitorDockerNet  = flag.String("monitor-docker-network", "", "Optional Docker network for ephemeral probe container")
		monitorDockerImgs = flag.String("monitor-docker-probe-images", "busybox:latest,alpine:latest", "Comma-separated probe images tried in order for ephemeral Docker checks")
		monitorDockerPull = flag.Bool("monitor-docker-pull", false, "Allow pulling a Docker probe image if none is cached locally")
		statusLogSize     = flag.Int("status-log-size", 200, "Max recent DNS/monitor log entries kept in memory for /status and /logs")
		statusLogLimit    = flag.Int("status-log-limit", 25, "Default number of recent log entries displayed on /status (override with ?logs=N)")
		statusRefresh     = flag.Int("status-refresh", 30, "Default auto-refresh interval in seconds for /status (0 disables; override with ?refresh=N)")
	)
	flag.Parse()

	cfg := &Config{
		ListenIP:                 *listenIP,
		TTL:                      time.Duration(*ttl) * time.Second,
		DockerHost:               *dockerHost,
		LogLevel:                 *logLevel,
		RateLimit:                *rateLimit,
		RateBurst:                *rateBurst,
		MaxCacheSize:             *maxCache,
		HTTPAddr:                 *httpAddr,
		DockerTimeout:            *dockerTimeout,
		ForwardTimeout:           *forwardTimeout,
		MonitorEnabled:           *monitorEnabled,
		MonitorInterval:          *monitorInterval,
		MonitorTimeout:           *monitorTimeout,
		MonitorLocalHosts:        splitCSV(*monitorLocalHosts),
		MonitorInternetDomains:   splitCSV(*monitorDomains),
		MonitorInternetIPs:       splitCSV(*monitorIPs),
		MonitorPublicDNS:         splitCSV(*monitorPublicDNS),
		MonitorHTTPURL:           strings.TrimSpace(*monitorHTTPURL),
		MonitorDockerProbe:       *monitorDockerPrb,
		MonitorDockerContainer:   strings.TrimSpace(*monitorDockerCtr),
		MonitorDockerNetwork:     strings.TrimSpace(*monitorDockerNet),
		MonitorDockerProbeImages: splitCSV(*monitorDockerImgs),
		MonitorDockerPull:        *monitorDockerPull,
		StatusLogSize:            *statusLogSize,
		StatusLogLimit:           *statusLogLimit,
		StatusRefresh:            *statusRefresh,
	}

	for _, t := range strings.Split(*tld, ",") {
		if t = strings.ToLower(strings.Trim(strings.TrimSpace(t), ".")); t != "" {
			cfg.TLDs = append(cfg.TLDs, t)
		}
	}

	cfg.Resolvers = splitCSV(*resolvers)

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func splitCSV(raw string) []string {
	var out []string
	for _, item := range strings.Split(raw, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func isValidIPOrHostPort(target string) bool {
	if net.ParseIP(target) != nil {
		return true
	}
	host, port, err := net.SplitHostPort(target)
	if err != nil || port == "" {
		return false
	}
	return net.ParseIP(host) != nil
}

// Validate checks all fields for correctness.
func (c *Config) Validate() error {
	if net.ParseIP(c.ListenIP) == nil {
		return fmt.Errorf("invalid listen IP %q", c.ListenIP)
	}
	if len(c.TLDs) == 0 {
		return fmt.Errorf("at least one TLD must be specified")
	}
	for _, tld := range c.TLDs {
		if tld == "" {
			return fmt.Errorf("TLD cannot be empty")
		}
		if strings.Contains(tld, ".") {
			return fmt.Errorf("TLD %q must not contain dots; use a single label like \"docker\"", tld)
		}
	}
	if c.TTL <= 0 {
		return fmt.Errorf("TTL must be a positive duration")
	}
	if len(c.Resolvers) == 0 {
		return fmt.Errorf("at least one fallback resolver must be specified")
	}
	for _, r := range c.Resolvers {
		if net.ParseIP(r) == nil {
			return fmt.Errorf("invalid resolver IP %q", r)
		}
	}
	if c.RateLimit < 0 {
		return fmt.Errorf("rate-limit must be >= 0")
	}
	if c.RateBurst < 1 {
		return fmt.Errorf("rate-burst must be >= 1")
	}
	validLevels := map[string]bool{"debug": true, "info": true, "warn": true, "error": true}
	if !validLevels[c.LogLevel] {
		return fmt.Errorf("invalid log-level %q; must be one of: debug, info, warn, error", c.LogLevel)
	}
	if c.MonitorEnabled {
		if c.MonitorInterval <= 0 {
			return fmt.Errorf("monitor-interval must be a positive duration")
		}
		if c.MonitorTimeout <= 0 {
			return fmt.Errorf("monitor-timeout must be a positive duration")
		}
		for _, ip := range c.MonitorInternetIPs {
			if !isValidIPOrHostPort(ip) {
				return fmt.Errorf("invalid monitor-internet-ips entry %q", ip)
			}
		}
		for _, srv := range c.MonitorPublicDNS {
			if !isValidIPOrHostPort(srv) {
				return fmt.Errorf("invalid monitor-public-dns entry %q", srv)
			}
		}
	}
	if c.StatusLogSize < 0 {
		return fmt.Errorf("status-log-size must be >= 0")
	}
	if c.StatusLogLimit < 0 {
		return fmt.Errorf("status-log-limit must be >= 0")
	}
	if c.StatusRefresh < 0 {
		return fmt.Errorf("status-refresh must be >= 0")
	}
	return nil
}

// LocalDomainSuffixes returns the FQDN suffixes for all managed TLDs (e.g. [".docker.", ".local."]).
func (c *Config) LocalDomainSuffixes() []string {
	suffixes := make([]string, len(c.TLDs))
	for i, tld := range c.TLDs {
		suffixes[i] = "." + tld + "."
	}
	return suffixes
}

// MatchLocalSuffix returns the matching TLD suffix for the given domain, or ""
// if the domain does not belong to any managed TLD.
func (c *Config) MatchLocalSuffix(domain string) string {
	for _, s := range c.LocalDomainSuffixes() {
		if strings.HasSuffix(domain, s) {
			return s
		}
	}
	return ""
}
