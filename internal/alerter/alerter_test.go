package alerter

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/StefanWallin/esos-webhook-alerter/internal/config"
	"github.com/StefanWallin/esos-webhook-alerter/internal/history"
)

// fakeSource is a scripted history.Source for policy tests.
type fakeSource struct {
	latest map[string]history.Latest
	outage map[string]time.Time
	stats  map[string]history.Stats
}

func (f *fakeSource) Latest(_ context.Context, id string) (history.Latest, error) {
	return f.latest[id], nil
}

func (f *fakeSource) OutageStart(_ context.Context, id string, _ time.Time) (time.Time, bool, error) {
	t, ok := f.outage[id]
	return t, ok, nil
}

func (f *fakeSource) Stats24h(_ context.Context, _ string, _ time.Duration) (map[string]history.Stats, error) {
	return f.stats, nil
}

func testConfig() *config.Config {
	tDir := func(prefix string) string {
		d, err := os.MkdirTemp("", "al-"+prefix)
		if err != nil {
			panic(err)
		}
		return d
	}
	cfg := &config.Config{
		Monitor: config.Monitor{
			Source:      "test",
			PollSeconds: 60,
			Alerts: config.Alerts{
				GracePeriod:   "5m",
				ReminderEvery: "15m",
			},
			StateDir: tDir("state"),
			Digest:   config.Digest{Timezone: "UTC", Window: "24h", NoDataEmoji: "⚪"},
		},
		Groups: []config.Group{{
			Name: "node1", Label: "Node One",
			Probes: []config.Probe{{Type: "ssh-server"}},
		}},
	}
	if err := cfg.Validate(); err != nil {
		panic(err)
	}
	return cfg
}

func checkFor(cfg *config.Config) config.Check { return cfg.Checks()[0] }

func alerterEngine(cfg *config.Config, src history.Source, now *time.Time, sent *[]string) *Engine {
	e := &Engine{
		Cfg:      cfg,
		Source:   src,
		Now:      func() time.Time { return *now },
		Send:     func(m string) { *sent = append(*sent, m) },
		StateDir: cfg.Monitor.StateDir,
	}
	return e
}

// TestAlertLifecycle walks the full policy: suppressed blip -> alert after
// 5 min -> cooldown silence -> still-DOWN reminder -> recovery message.
func TestAlertLifecycle(t *testing.T) {
	cfg := testConfig()
	c := checkFor(cfg)
	base := time.Unix(1_700_000_000, 0)
	now := base
	var sent []string

	src := &fakeSource{latest: map[string]history.Latest{}, outage: map[string]time.Time{}}
	engine := alerterEngine(cfg, src, &now, &sent)

	// outage begins at base (recorder recorded DOWN)
	src.latest[c.ID] = history.Latest{Status: "DOWN", Detail: "FAIL connect timeout", At: base}
	src.outage[c.ID] = base

	if msgs := cycle(t, engine); len(msgs) != 0 {
		t.Fatalf("fresh down must stay silent (blip suppression): %v", msgs)
	}

	// minute 6: first alert fires
	now = base.Add(6 * time.Minute)
	msgs := cycle(t, engine)
	if len(msgs) != 1 || !strings.HasPrefix(msgs[0], "❌ [Node One] ssh-server: DOWN") {
		t.Fatalf("expected DOWN alert: %v", msgs)
	}

	// minute 7: cooldown not elapsed -> silent
	now = base.Add(7 * time.Minute)
	if msgs := cycle(t, engine); len(msgs) != 0 {
		t.Fatalf("cooldown not respected: %v", msgs)
	}

	// minute 23: reminder fires with readable total (first alert at 6m,
	// cooldown 15 min -> earliest reminder at 21m)
	now = base.Add(23 * time.Minute)
	msgs = cycle(t, engine)
	if len(msgs) != 1 || !strings.Contains(msgs[0], "still DOWN (total 23m 0s)") {
		t.Fatalf("expected still-DOWN reminder: %v", msgs)
	}

	// minute 30: recovery -> readable duration
	src.latest[c.ID] = history.Latest{Status: "OK", Detail: "OK", At: base.Add(30 * time.Minute)}
	now = base.Add(30 * time.Minute)
	msgs = cycle(t, engine)
	if len(msgs) != 1 || !strings.HasPrefix(msgs[0], "✅ [Node One] ssh-server: recovered (was down 30m 0s)") {
		t.Fatalf("expected recovery alert: %v", msgs)
	}
}

// TestBlipSilent pins that outages shorter than alert_after produce nothing.
func TestBlipSilent(t *testing.T) {
	cfg := testConfig()
	c := checkFor(cfg)
	base := time.Unix(1_700_000_000, 0)
	now := base
	var sent []string
	src := &fakeSource{latest: map[string]history.Latest{}, outage: map[string]time.Time{}}
	engine := alerterEngine(cfg, src, &now, &sent)

	src.latest[c.ID] = history.Latest{Status: "DOWN", Detail: "FAIL connect timeout", At: base}
	src.outage[c.ID] = base
	engine.Cycle(context.Background())

	src.latest[c.ID] = history.Latest{Status: "OK", Detail: "OK", At: base.Add(90 * time.Second)}
	now = base.Add(90 * time.Second)
	if msgs := cycle(t, engine); len(msgs) != 0 {
		t.Fatalf("short blip must produce no alerts, got %v", msgs)
	}
}

// TestRestartDuringOutage proves the state machine recovers its view from
// recorded history: a fresh alerter spotting an ongoing outage alerts after
// the suppression window even without local state files.
func TestRestartDuringOutage(t *testing.T) {
	cfg := testConfig()
	c := checkFor(cfg)
	base := time.Unix(1_700_000_000, 0)
	now := base.Add(2 * time.Hour) // outage started 1h ago
	var sent []string
	src := &fakeSource{latest: map[string]history.Latest{}, outage: map[string]time.Time{}}
	src.latest[c.ID] = history.Latest{Status: "DOWN", Detail: "FAIL connect timeout", At: base.Add(time.Hour)}
	src.outage[c.ID] = base.Add(time.Hour)
	engine := alerterEngine(cfg, src, &now, &sent)

	// first cycle after restart: fresh state == "transition" -> recorded
	// silently (blip-suppression design; alerts belong to later cycles)
	if msgs := cycle(t, engine); len(msgs) != 0 {
		t.Fatalf("first post-restart poll should stay silent, got %v", msgs)
	}
	// second cycle: prev == DOWN -> fresh alert with the recorded outage
	msgs := cycle(t, engine)
	if len(msgs) != 1 || !strings.HasPrefix(msgs[0], "❌ [Node One] ssh-server: DOWN") {
		t.Fatalf("second poll should alert with recorded outage duration: %v", msgs)
	}
}

func TestDigestRendering(t *testing.T) {
	cfg := testConfig()
	cfg.Groups = []config.Group{
		{Name: "n1", Label: "Alpha", Probes: []config.Probe{
			{Type: "ssh-server"},
			{Type: "http", ID: "ui", Label: "UI"},
		}},
		{Name: "edge", Label: "Beta", Probes: []config.Probe{{Type: "tcp", ID: "gate", Label: "Gateway"}}},
	}
	base := time.Unix(1_700_000_000, 0)
	var sent []string
	src := &fakeSource{stats: map[string]history.Stats{
		"n1-ssh": {Total: 100, OK: 100}, // green
		"ui":     {Total: 100, OK: 97},  // yellow
		"gate":   {Total: 100, OK: 40},  // red
	}}
	engine := alerterEngine(cfg, src, &base, &sent)
	if err := engine.Digest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 {
		t.Fatal("digest must be one message")
	}
	msg := sent[0]
	for _, want := range []string{
		"**🚨 Daily uptime —", "[test]",
		"🚨 [Beta] Gateway (up 40% last 1d, critical)",
		"⚠️ [Alpha] UI (up 97% last 1d, warning)",
		"✅ [Alpha] ssh-server (up 100% last 1d, healthy)",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("digest missing %q in:\n%s", want, msg)
		}
	}

	// no-data shows white circle in a follow-up digest
	delete(src.stats, "n1-ssh")
	sent = nil
	if err := engine.Digest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent[0], "⚪ [Alpha] ssh-server (no data last 24h)") {
		t.Fatalf("no-data := white circle, got %s", sent[0])
	}
	// the digest headline emoji reflects the worst rating; a final digest
	// with everything healthy headlines with ✅
	src.stats["n1-ssh"] = history.Stats{Total: 100, OK: 100}
	delete(src.stats, "ui")
	delete(src.stats, "gate")
	sent = nil
	if err := engine.Digest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sent[0], "**✅ Daily uptime —") {
		t.Fatalf("all-healthy digest must headline ✅, got %s", sent[0])
	}
}

func TestWebhookWiringValidation(t *testing.T) {
	cfg := testConfig()
	if err := cfg.ValidateWebhook(""); err == nil {
		t.Fatal("no path and no env must be an error")
	}
	if err := cfg.ValidateWebhook("/run/upm/discord-webhook"); err != nil {
		t.Fatalf("env fallback accepted, got %v", err)
	}
	cfg.Monitor.Webhook = config.Webhook{SecretName: "uptime-monitor-secrets", SecretKey: "discord-webhook", Path: "/run/upm/discord-webhook"}
	if err := cfg.ValidateWebhook(""); err != nil {
		t.Fatalf("config path accepted, got %v", err)
	}
}

// cycle runs one alerter cycle and returns the messages the engine produced
// (via the captured Send sink), failing the test on cycle errors.
func cycle(t *testing.T, e *Engine) []string {
	t.Helper()
	// temporarily swap Send to collect messages deterministically
	orig := e.Send
	var got []string
	e.Send = func(m string) { got = append(got, m) }
	defer func() { e.Send = orig }()
	if err := e.Cycle(context.Background()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	return got
}
