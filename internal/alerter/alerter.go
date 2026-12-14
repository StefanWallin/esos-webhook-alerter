// Package alerter implements the notification policy on top of recorded
// uptime history: down/recovery webhook notifications with blip suppression
// and cooldown reminders, plus the daily stoplight digest. It consumes the
// history written by the recorder component and executes no probes itself.
package alerter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/StefanWallin/esos-webhook-alerter/internal/config"
	"github.com/StefanWallin/esos-webhook-alerter/internal/history"
)

// Engine drives the alert cycle against a history source.
type Engine struct {
	Cfg      *config.Config
	Source   history.Source
	Now      func() time.Time
	Send     func(msg string)
	StateDir string
}

// Policy is the alert behaviour view of the config.
type Policy struct {
	Source   string
	AlertFor time.Duration
	Cooldown time.Duration
}

// Cycle polls the history source once and evaluates every check.
func (e *Engine) Cycle(ctx context.Context) error {
	now := e.Now()
	var msgs []string
	var errs []string
	for _, c := range e.Cfg.Checks() {
		latest, err := e.Source.Latest(ctx, c.ID)
		if err != nil {
			errs = append(errs, fmt.Sprintf("latest %s: %v", c.ID, err))
			continue // one broken check must not stop the others
		}
		if latest.Status == "" {
			continue // no data recorded yet
		}
		msgs = append(msgs, e.evaluate(c, latest, now)...)
	}
	for _, m := range msgs {
		e.Send(m)
	}
	if len(errs) > 0 {
		return fmt.Errorf("alerter cycle completed with errors: %s", strings.Join(errs, "; "))
	}
	return nil
}

// evaluate decides the notifications for one check id.
func (e *Engine) evaluate(c config.Check, latest history.Latest, now time.Time) []string {
	pol := e.Policy()
	dir := e.StateDir
	prev := ReadFile(StatePath(dir, c.ID, ".state"))
	downSince := ReadTime(StatePath(dir, c.ID, ".down_since"))

	if prev == latest.Status {
		if latest.Status != "DOWN" {
			return nil
		}
		if downSince.IsZero() {
			start, ok, _ := e.Source.OutageStart(context.Background(), c.ID, time.Time{})
			if ok {
				downSince = start
				WriteTime(StatePath(dir, c.ID, ".down_since"), start)
			} else {
				downSince = now
				WriteTime(StatePath(dir, c.ID, ".down_since"), now)
			}
		}
		downFor := now.Sub(downSince)
		if downFor < pol.AlertFor {
			return nil // inside the blip suppression window
		}
		notified := ReadTime(StatePath(dir, c.ID, ".notified"))
		if notified.IsZero() {
			WriteTime(StatePath(dir, c.ID, ".notified"), now)
			return []string{fmt.Sprintf("❌ [%s] %s: DOWN — %s [%s]",
				c.GroupLabel, c.Label, strings.TrimSpace(latest.Detail), pol.Source)}
		}
		if now.Sub(notified) >= pol.Cooldown {
			WriteTime(StatePath(dir, c.ID, ".notified"), now)
			return []string{fmt.Sprintf("❌ [%s] %s: still DOWN (total %s) [%s]",
				c.GroupLabel, c.Label, FormatDuration(int64(downFor.Seconds())), pol.Source)}
		}
		return nil
	}

	// state changed between polls
	switch latest.Status {
	case "DOWN":
		start, ok, _ := e.Source.OutageStart(context.Background(), c.ID, time.Time{})
		if !ok {
			start = latest.At
		}
		WriteTime(StatePath(dir, c.ID, ".down_since"), start)
		RemoveFile(StatePath(dir, c.ID, ".notified"))
		WriteFile(StatePath(dir, c.ID, ".state"), latest.Status)
		// short blips produce no notifications at all
		return nil
	default: // OK = recovery
		var wasDownFor time.Duration
		if !downSince.IsZero() {
			wasDownFor = now.Sub(downSince)
		}
		RemoveFile(StatePath(dir, c.ID, ".down_since"))
		RemoveFile(StatePath(dir, c.ID, ".notified"))
		WriteFile(StatePath(dir, c.ID, ".state"), latest.Status)
		if wasDownFor >= pol.AlertFor {
			return []string{fmt.Sprintf("✅ [%s] %s: recovered (was down %s) [%s]",
				c.GroupLabel, c.Label, FormatDuration(int64(wasDownFor.Seconds())), pol.Source)}
		}
		return nil
	}
}

// Policy builds the behaviour view from the config.
func (e *Engine) Policy() Policy {
	return Policy{
		Source:   e.Cfg.Monitor.Source,
		AlertFor: time.Duration(e.Cfg.Monitor.AlertAfterSeconds) * time.Second,
		Cooldown: time.Duration(e.Cfg.Monitor.CooldownSeconds) * time.Second,
	}
}

// Digest renders and posts the daily 24 h stoplight for every group.
func (e *Engine) Digest(ctx context.Context) error {
	stats, err := e.Source.Stats24h(ctx, e.esIndex())
	if err != nil {
		return err
	}
	loc, err := time.LoadLocation(e.Cfg.Monitor.Digest.Timezone)
	if err != nil {
		return fmt.Errorf("digest timezone: %w", err)
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("🗓️ Daily uptime — %s — [%s]",
		e.Now().In(loc).Format("2006-01-02 15:04"), e.Cfg.Monitor.Source))
	green, yellow := e.Cfg.Monitor.Digest.GreenPct, e.Cfg.Monitor.Digest.YellowPct

	for _, g := range e.Cfg.Groups {
		type row struct{ emoji, label, text string }
		rows := make([]row, 0, len(g.Probes))
		for _, p := range g.Probes {
			id := p.EffectiveID(g)
			st, ok := stats[id]
			emoji, text := "⚪", "no data last 24h"
			if ok && st.Total > 0 {
				pct := 100 * st.OK / st.Total
				switch {
				case pct >= green:
					emoji = "🟢"
				case pct >= yellow:
					emoji = "🟡"
				default:
					emoji = "🔴"
				}
				text = fmt.Sprintf("up %d%% last 24h", pct)
			}
			rows = append(rows, row{emoji, p.DisplayLabel(), text})
		}
		if len(rows) == 0 {
			continue
		}
		b.WriteString("\n\n**" + g.Label + "**")
		for _, r := range rows {
			b.WriteString(fmt.Sprintf("\n- %s %s (%s)", r.emoji, r.label, r.text))
		}
	}
	e.Send(b.String())
	return nil
}

func (e *Engine) esIndex() string {
	if e.Cfg.Monitor.ES != nil {
		return e.Cfg.Monitor.ES.Index
	}
	return "uptime-monitor"
}

// ------------------------------------------------------------- file state

// StatePath builds a per-check state file path.
func StatePath(dir, id, suffix string) string {
	return filepath.Join(dir, id+suffix)
}

// ReadFile returns the trimmed file content ("" when missing).
func ReadFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// WriteFile writes trimmed content with sane permissions.
func WriteFile(path, content string) {
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	_ = os.WriteFile(path, []byte(content), 0o644)
}

// RemoveFile deletes a file, ignoring missing files.
func RemoveFile(path string) { _ = os.Remove(path) }

// ReadTime reads an epoch-seconds file; unknown/garbage returns zero time.
func ReadTime(path string) time.Time {
	v := ReadFile(path)
	if v == "" {
		return time.Time{}
	}
	sec, err := strconv.ParseInt(v, 10, 64)
	if err != nil || sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

// WriteTime stores an epoch-seconds value.
func WriteTime(path string, t time.Time) {
	WriteFile(path, fmt.Sprintf("%d", t.Unix()))
}

// FormatDuration renders a duration in "2 days 3h 45m" style.
func FormatDuration(seconds int64) string {
	if seconds < 0 {
		seconds = 0
	}
	const day = 86400
	d := seconds / day
	h := (seconds % day) / 3600
	m := (seconds % 3600) / 60
	s := seconds % 60
	switch {
	case d > 0:
		unit := "day"
		if d != 1 {
			unit = "days"
		}
		return fmt.Sprintf("%d %s %dh %dm", d, unit, h, m)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm %ds", m, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

// PostWebhook delivers a Discord webhook message; transport errors are
// returned, the caller decides how hard to treat them.
func PostWebhook(webhook, msg string) error {
	if webhook == "" {
		return nil
	}
	payload, _ := json.Marshal(map[string]string{"content": msg})
	req, err := http.NewRequest(http.MethodPost, webhook, strings.NewReader(string(payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return nil
}
