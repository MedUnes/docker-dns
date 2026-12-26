package logbuf

import (
	"bytes"
	"log/slog"
	"testing"
)

func TestBuffer_RingOverwriteAndOrdering(t *testing.T) {
	b := New(3)
	b.Add(Entry{Source: "dns", Level: "INFO", Message: "first"})
	b.Add(Entry{Source: "monitor", Level: "WARN", Message: "second"})
	b.Add(Entry{Source: "dns", Level: "ERROR", Message: "third"})
	b.Add(Entry{Source: "dns", Level: "INFO", Message: "fourth"})

	recent := b.Recent(10, "", "")
	if len(recent) != 3 {
		t.Fatalf("len = %d, want 3", len(recent))
	}
	want := []string{"fourth", "third", "second"}
	for i, w := range want {
		if recent[i].Message != w {
			t.Errorf("recent[%d] = %q, want %q", i, recent[i].Message, w)
		}
	}

	// Limit & filters
	dnsOnly := b.Recent(1, "dns", "")
	if len(dnsOnly) != 1 || dnsOnly[0].Message != "fourth" {
		t.Errorf("dnsOnly = %+v, want [fourth]", dnsOnly)
	}
	warnOnly := b.Recent(10, "", "warn")
	if len(warnOnly) != 1 || warnOnly[0].Message != "second" {
		t.Errorf("warnOnly = %+v, want [second]", warnOnly)
	}
}

func TestBuffer_WrapHandler(t *testing.T) {
	var out bytes.Buffer
	base := slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})
	buf := New(10)
	logger := slog.New(buf.WrapHandler(base, slog.LevelInfo))

	logger.Debug("ignored debug message")
	logger.Info("connectivity monitor check passed", "diagnosis", "All OK")
	logger.Error("docker lookup failed", "domain", "app.docker.")

	recent := buf.Recent(10, "", "")
	if len(recent) != 2 {
		t.Fatalf("captured %d entries, want 2", len(recent))
	}
	if recent[0].Source != "dns" || recent[0].Level != "ERROR" {
		t.Errorf("entry 0 = %+v, want source=dns level=ERROR", recent[0])
	}
	if recent[1].Source != "monitor" || recent[1].Level != "INFO" {
		t.Errorf("entry 1 = %+v, want source=monitor level=INFO", recent[1])
	}
}
