package server

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"html/template"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/medunes/docker-dns/internal/logbuf"
	"github.com/medunes/docker-dns/internal/monitor"
)

//go:embed status.html
var statusPageHTML string

var statusTemplate = template.Must(template.New("status").Parse(statusPageHTML))

type statusServerConfig struct {
	ListenIP        string   `json:"listen_ip"`
	TLDs            []string `json:"tlds"`
	Resolvers       []string `json:"resolvers"`
	TTLSeconds      int64    `json:"ttl_seconds"`
	MonitorInterval string   `json:"monitor_interval,omitempty"`
}

type statusMetrics struct {
	QueriesTotal   uint64  `json:"queries_total"`
	CacheHits      uint64  `json:"cache_hits"`
	CacheMisses    uint64  `json:"cache_misses"`
	CacheHitRate   float64 `json:"cache_hit_rate"`
	CacheEntries   int     `json:"cache_entries"`
	DockerLookups  uint64  `json:"docker_lookups"`
	DockerErrors   uint64  `json:"docker_errors"`
	ForwardQueries uint64  `json:"forward_queries"`
	ForwardErrors  uint64  `json:"forward_errors"`
	RateLimited    uint64  `json:"rate_limited"`
}

type statusPayload struct {
	GeneratedAt    time.Time          `json:"generated_at"`
	Hostname       string             `json:"hostname"`
	UptimeSeconds  int64              `json:"uptime_seconds"`
	OverallStatus  string             `json:"overall_status"`
	ServerConfig   statusServerConfig `json:"server_config"`
	Metrics        statusMetrics      `json:"metrics"`
	Monitor        *monitor.Report    `json:"monitor,omitempty"`
	Logs           []logbuf.Entry     `json:"logs"`
	LogLimit       int                `json:"log_limit"`
	LogCapacity    int                `json:"log_capacity"`
	RefreshSeconds int                `json:"refresh_seconds"`
}

func (s *Server) buildStatusPayload(r *http.Request) statusPayload {
	logLimit := s.resolveLogLimit(r)
	refreshSec := s.resolveRefreshSeconds(r)
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	level := strings.TrimSpace(r.URL.Query().Get("level"))

	hostname, _ := os.Hostname()
	cs := s.cache.Stats()
	hits := s.metrics.CacheHits.Load()
	misses := s.metrics.CacheMisses.Load()
	var hitRate float64
	if total := hits + misses; total > 0 {
		hitRate = float64(hits) / float64(total) * 100
	}

	payload := statusPayload{
		GeneratedAt:   time.Now().UTC(),
		Hostname:      hostname,
		UptimeSeconds: int64(time.Since(s.startedAt).Seconds()),
		OverallStatus: "ok",
		ServerConfig: statusServerConfig{
			ListenIP:   s.cfg.ListenIP,
			TLDs:       s.cfg.TLDs,
			Resolvers:  s.cfg.Resolvers,
			TTLSeconds: int64(s.cfg.TTL.Seconds()),
		},
		Metrics: statusMetrics{
			QueriesTotal:   s.metrics.QueriesTotal.Load(),
			CacheHits:      hits,
			CacheMisses:    misses,
			CacheHitRate:   hitRate,
			CacheEntries:   cs.Entries,
			DockerLookups:  s.metrics.DockerLookups.Load(),
			DockerErrors:   s.metrics.DockerErrors.Load(),
			ForwardQueries: s.metrics.ForwardQueries.Load(),
			ForwardErrors:  s.metrics.ForwardErrors.Load(),
			RateLimited:    s.metrics.RateLimited.Load(),
		},
		Logs:           []logbuf.Entry{},
		LogLimit:       logLimit,
		LogCapacity:    s.logBuf.Capacity(),
		RefreshSeconds: refreshSec,
	}

	if s.monitor != nil {
		payload.ServerConfig.MonitorInterval = s.cfg.MonitorInterval.String()
		if rep, ok := s.monitor.Latest(); ok {
			repCopy := rep
			payload.Monitor = &repCopy
			payload.OverallStatus = string(rep.Status)
		} else {
			payload.OverallStatus = "pending"
		}
	}

	if s.logBuf != nil && logLimit > 0 {
		payload.Logs = s.logBuf.Recent(logLimit, source, level)
	}

	return payload
}

func (s *Server) resolveLogLimit(r *http.Request) int {
	limit := s.cfg.StatusLogLimit
	if limit <= 0 {
		limit = 25
	}
	raw := r.URL.Query().Get("logs")
	if raw == "" {
		raw = r.URL.Query().Get("limit")
	}
	if raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			limit = n
		}
	}
	if limit > 1000 {
		limit = 1000
	}
	return limit
}

func (s *Server) resolveRefreshSeconds(r *http.Request) int {
	refresh := s.cfg.StatusRefresh
	if refresh == 0 && s.cfg.StatusLogSize == 0 && s.cfg.StatusLogLimit == 0 {
		refresh = 30
	}
	if raw := r.URL.Query().Get("refresh"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			refresh = n
		}
	}
	if refresh > 3600 {
		refresh = 3600
	}
	return refresh
}

func (s *Server) httpStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method not allowed; use GET"}`))
		return
	}

	payload := s.buildStatusPayload(r)
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "failed to serialize status payload", http.StatusInternalServerError)
		return
	}

	// Prevent accidental </script> termination inside the embedded JSON script tag.
	safeJSON := bytes.ReplaceAll(rawJSON, []byte("</"), []byte(`<\/`))

	var rendered bytes.Buffer
	err = statusTemplate.Execute(&rendered, struct {
		InitialJSON template.JS
	}{
		InitialJSON: template.JS(safeJSON),
	})
	if err != nil {
		http.Error(w, "failed to render status page", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(rendered.Bytes())
}

func (s *Server) httpStatusData(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method not allowed; use GET"}`))
		return
	}

	payload := s.buildStatusPayload(r)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) httpLogs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method not allowed; use GET"}`))
		return
	}

	limit := s.resolveLogLimit(r)
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	level := strings.TrimSpace(r.URL.Query().Get("level"))

	entries := []logbuf.Entry{}
	if s.logBuf != nil && limit > 0 {
		entries = s.logBuf.Recent(limit, source, level)
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"limit":    limit,
		"capacity": s.logBuf.Capacity(),
		"count":    len(entries),
		"entries":  entries,
	})
}
