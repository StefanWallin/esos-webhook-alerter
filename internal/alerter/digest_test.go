package alerter

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/StefanWallin/esos-webhook-alerter/internal/config"
	"github.com/StefanWallin/esos-webhook-alerter/internal/history"
)

// digestConfig: two groups; the digest test drives probe ids
// ok-check / warn-check / crit-check / nodata-check.
func digestConfig() *config.Config {
	cfg := testConfig() // monitoring dirs etc. are irrelevant for the digest
	cfg.Groups = []config.Group{
		{Name: "g1", Label: "Alpha", Probes: []config.Probe{
			{Type: "ssh-server", ID: "warn-check", Label: "ssh-server"},
			{Type: "ssh-server", ID: "ok-check", Label: "ssh-server"},
		}},
		{Name: "g2", Label: "Beta", Probes: []config.Probe{
			{Type: "ssh-server", ID: "crit-check", Label: "ssh-server"},
			{Type: "ssh-server", ID: "nodata-check", Label: "ssh-server"},
		}},
	}
	if err := cfg.Validate(); err != nil {
		panic(err)
	}
	return cfg
}

func TestDigestSeverityLayout(t *testing.T) {
	cfg := digestConfig()
	now := time.Unix(1_700_000_000, 0)
	var sent []string

	src := &fakeSource{stats: map[string]history.Stats{
		// 94 % -> 🚨 critical, 97 % -> ⚠️ warning, 100 % -> ✅, missing -> ⚪
		"crit-check": {Total: 1000, OK: 940},
		"warn-check": {Total: 1000, OK: 970},
		"ok-check":   {Total: 1000, OK: 1000},
	}}
	e := alerterEngine(cfg, src, &now, &sent)
	if err := e.Digest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 {
		t.Fatalf("exactly one message expected, got %d: %v", len(sent), sent)
	}
	msg := sent[0]

	if !strings.HasPrefix(msg, "**🚨 Daily uptime — ") {
		t.Fatalf("headline must carry the worst rating (🚨), got: %q", firstLine(msg))
	}
	// severity order: crit before warn before ok/nodata; ties keep config order
	lines := digestRows(msg)
	want := []string{"🚨 [Beta] ssh-server", "⚠️ [Alpha] ssh-server", "✅ [Alpha] ssh-server", "⚪ [Beta] ssh-server"}
	if len(lines) != len(want) {
		t.Fatalf("row count = %d, want %d\n%s", len(lines), len(want), msg)
	}
	for i, w := range want {
		if !strings.HasPrefix(lines[i], "- "+w) {
			t.Fatalf("row %d = %q, want prefix %q\n%s", i, lines[i], w, msg)
		}
	}
	// thresholds rendering
	if !strings.Contains(msg, "up 94% last 1d, critical") ||
		!strings.Contains(msg, "up 97% last 1d, warning") ||
		!strings.Contains(msg, "up 100% last 1d, healthy") {
		t.Fatalf("severity texts wrong:\n%s", msg)
	}
	if !strings.Contains(msg, "(no data last 24h)") {
		t.Fatalf("no-data row text wrong:\n%s", msg)
	}
}

func TestDigestAllGoodHeadline(t *testing.T) {
	cfg := digestConfig()
	now := time.Unix(1_700_000_000, 0)
	var sent []string
	src := &fakeSource{stats: map[string]history.Stats{
		"ok-check":   {Total: 1440, OK: 1440},
		"warn-check": {Total: 1440, OK: 1440},
		"crit-check": {Total: 1440, OK: 1440},
	}}
	e := alerterEngine(cfg, src, &now, &sent)
	if err := e.Digest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sent[0], "**✅ Daily uptime — ") {
		t.Fatalf("all-good digest must headline ✅: %q", sent[0])
	}
	if strings.Contains(sent[0], "🚨") || strings.Contains(sent[0], "⚠️") {
		t.Fatalf("no severity rows expected:\n%s", sent[0])
	}
}

func TestDigestNoDataNeverElevatesHeadline(t *testing.T) {
	cfg := digestConfig()
	now := time.Unix(1_700_000_000, 0)
	var sent []string
	src := &fakeSource{stats: map[string]history.Stats{}} // nothing at all
	e := alerterEngine(cfg, src, &now, &sent)
	if err := e.Digest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sent[0], "**✅ Daily uptime — ") {
		t.Fatalf("⚪ rows must not elevate the headline: %q", sent[0])
	}
}

// digestRows returns the "- emoji ..." lines of a digest message.
func digestRows(msg string) []string {
	var out []string
	for _, l := range strings.Split(msg, "\n") {
		if strings.HasPrefix(l, "- ") {
			out = append(out, l)
		}
	}
	return out
}

func firstLine(msg string) string {
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		return msg[:i]
	}
	return msg
}
