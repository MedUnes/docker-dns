// Package logbuf provides a thread-safe in-memory ring buffer for recent
// structured DNS and monitor log entries, plus an slog.Handler wrapper so
// standard log records are captured automatically.
package logbuf

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Entry represents a single captured log record displayed on /status and /logs.
type Entry struct {
	Timestamp time.Time      `json:"timestamp"`
	Level     string         `json:"level"`
	Source    string         `json:"source"`
	Message   string         `json:"message"`
	Attrs     map[string]any `json:"attrs,omitempty"`
}

// Buffer is a bounded, concurrency-safe ring buffer of recent log entries.
type Buffer struct {
	mu      sync.RWMutex
	entries []Entry
	maxSize int
	next    int
	count   int
}

// New creates a Buffer holding up to maxSize entries. If maxSize <= 0, the
// buffer acts as a no-op sink.
func New(maxSize int) *Buffer {
	if maxSize <= 0 {
		return &Buffer{}
	}
	return &Buffer{
		entries: make([]Entry, maxSize),
		maxSize: maxSize,
	}
}

// Add appends a structured Entry to the ring buffer.
func (b *Buffer) Add(e Entry) {
	if b == nil || b.maxSize <= 0 {
		return
	}
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC()
	} else {
		e.Timestamp = e.Timestamp.UTC()
	}
	if e.Level == "" {
		e.Level = "INFO"
	} else {
		e.Level = strings.ToUpper(e.Level)
	}
	if e.Source == "" {
		e.Source = "server"
	}

	b.mu.Lock()
	b.entries[b.next] = e
	b.next = (b.next + 1) % b.maxSize
	if b.count < b.maxSize {
		b.count++
	}
	b.mu.Unlock()
}

// Recent returns up to limit most recent entries in newest-first order.
// If limit <= 0 or exceeds available entries, all buffered entries are returned.
// Optional source and minLevel filters can narrow results (empty string = no filter).
func (b *Buffer) Recent(limit int, source, level string) []Entry {
	if b == nil || b.maxSize <= 0 {
		return []Entry{}
	}

	sourceFilter := strings.ToLower(strings.TrimSpace(source))
	levelFilter := strings.ToUpper(strings.TrimSpace(level))

	b.mu.RLock()
	defer b.mu.RUnlock()

	if b.count == 0 {
		return []Entry{}
	}

	capOut := b.count
	if limit > 0 && limit < capOut {
		capOut = limit
	}
	out := make([]Entry, 0, capOut)

	// Walk backwards from most recent entry.
	for i := 0; i < b.count; i++ {
		idx := (b.next - 1 - i + b.maxSize) % b.maxSize
		e := b.entries[idx]
		if sourceFilter != "" && strings.ToLower(e.Source) != sourceFilter {
			continue
		}
		if levelFilter != "" && strings.ToUpper(e.Level) != levelFilter {
			continue
		}
		out = append(out, e)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// Capacity returns the maximum number of entries retained by the buffer.
func (b *Buffer) Capacity() int {
	if b == nil {
		return 0
	}
	return b.maxSize
}

// WrapHandler wraps an existing slog.Handler so all records handled at or above
// minLevel (default INFO) are mirrored into the Buffer while forwarding every
// call unchanged to next.
func (b *Buffer) WrapHandler(next slog.Handler, minLevel slog.Level) slog.Handler {
	if b == nil || b.maxSize <= 0 {
		return next
	}
	return &teeHandler{
		next:     next,
		buf:      b,
		minLevel: minLevel,
	}
}

type teeHandler struct {
	next     slog.Handler
	buf      *Buffer
	minLevel slog.Level
	attrs    []slog.Attr
	groups   []string
}

func (h *teeHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *teeHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= h.minLevel {
		attrs := make(map[string]any)
		prefix := ""
		if len(h.groups) > 0 {
			prefix = strings.Join(h.groups, ".") + "."
		}
		for _, a := range h.attrs {
			attrs[prefix+a.Key] = attrValue(a.Value)
		}
		r.Attrs(func(a slog.Attr) bool {
			attrs[prefix+a.Key] = attrValue(a.Value)
			return true
		})

		source := inferSource(r.Message, attrs)
		var attrMap map[string]any
		if len(attrs) > 0 {
			attrMap = attrs
		}
		h.buf.Add(Entry{
			Timestamp: r.Time,
			Level:     r.Level.String(),
			Source:    source,
			Message:   r.Message,
			Attrs:     attrMap,
		})
	}
	return h.next.Handle(ctx, r)
}

func (h *teeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	merged := make([]slog.Attr, 0, len(h.attrs)+len(attrs))
	merged = append(merged, h.attrs...)
	merged = append(merged, attrs...)
	return &teeHandler{
		next:     h.next.WithAttrs(attrs),
		buf:      h.buf,
		minLevel: h.minLevel,
		attrs:    merged,
		groups:   h.groups,
	}
}

func (h *teeHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	groups := make([]string, 0, len(h.groups)+1)
	groups = append(groups, h.groups...)
	groups = append(groups, name)
	return &teeHandler{
		next:     h.next.WithGroup(name),
		buf:      h.buf,
		minLevel: h.minLevel,
		attrs:    h.attrs,
		groups:   groups,
	}
}

func attrValue(v slog.Value) any {
	v = v.Resolve()
	switch v.Kind() {
	case slog.KindDuration:
		return v.Duration().String()
	case slog.KindTime:
		return v.Time().UTC().Format(time.RFC3339)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			return err.Error()
		}
		return v.Any()
	default:
		return v.Any()
	}
}

func inferSource(msg string, attrs map[string]any) string {
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "monitor") || attrs["diagnosis"] != nil || attrs["dns_fingerprint"] != nil:
		return "monitor"
	case strings.Contains(lower, "docker") || strings.Contains(lower, "forward") || strings.Contains(lower, "query") || strings.Contains(lower, "rate limit") || attrs["domain"] != nil:
		return "dns"
	default:
		return "server"
	}
}
