package alerter

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/StefanWallin/esos-webhook-alerter/internal/config"
)

// severityRank orders the row ratings for the digest — critical rows
// first; ties keep their configured (probe) order via a stable sort:
// 🚨 critical (e.g. up < 95 %), ⚠️ warning (up < 98 %), ✅ good.
// Unrecognised/no-data emoji (⚪) rank as good and never elevate the
// headline.
func severityRank(emoji string) int {
	switch emoji {
	case "🚨":
		return 0
	case "⚠️":
		return 1
	default:
		return 2
	}
}

var severityEmoji = map[int]string{
	0: "🚨",
	1: "⚠️",
	2: "✅",
}

// Digest renders and posts the daily stoplight message. Every check row is
// effectively a configurable "search": the uptime ratio of that check over
// its digest window, matched against the emoji levels resolved with the
// documented precedence (probe > group > global).
//
// Rows are severity-ranked (critical-first, stable) and flattened, the
// group travels inside the row as [Group] label; the headline shows the
// worst rating present (same scheme as banana's 09:00 update digest).
func (e *Engine) Digest(ctx context.Context) error {
	_, digestWindow, err := e.Cfg.DigestWindow()
	if err != nil {
		return err
	}
	stats, err := e.Source.Stats24h(ctx, e.esIndex(), digestWindow)
	if err != nil {
		return err
	}
	loc, err := time.LoadLocation(e.Cfg.Monitor.Digest.Timezone)
	if err != nil {
		return fmt.Errorf("digest timezone: %w", err)
	}

	type row struct {
		emoji, group, label, text string
	}
	rows := make([]row, 0, len(e.Cfg.Checks()))
	worst := 2 // ✅
	for _, g := range e.Cfg.Groups {
		for _, p := range g.Probes {
			id := p.EffectiveID(g)
			st, hasData := stats[id]
			if !hasData || st.Total == 0 {
				rows = append(rows, row{
					emoji: e.Cfg.Monitor.Digest.NoDataEmoji,
					group: g.Label,
					label: p.DisplayLabel(),
					text:  "no data last 24h",
				})
				continue
			}
			pct := 100 * st.OK / st.Total
			levels := e.Cfg.LevelsFor(id)
			emoji, levelText := matchLevel(levels, pct)
			_, winDur, werr := e.Cfg.WindowFor(id)
			if werr != nil {
				return werr
			}
			text := fmt.Sprintf("up %d%% %s", pct, humanWindow(winDur))
			if levelText != "" {
				text += ", " + levelText
			}
			rows = append(rows, row{emoji: emoji, group: g.Label, label: p.DisplayLabel(), text: text})
			if r := severityRank(emoji); r < worst {
				worst = r
			}
		}
	}

	sort.SliceStable(rows, func(i, j int) bool {
		return severityRank(rows[i].emoji) < severityRank(rows[j].emoji)
	})

	var b strings.Builder
	fmt.Fprintf(&b, "**%s Daily uptime — %s — [%s]**",
		severityEmoji[worst], e.Now().In(loc).Format("2006-01-02 15:04"), e.Cfg.Monitor.Source)
	for _, r := range rows {
		fmt.Fprintf(&b, "\n- %s [%s] %s (%s)", r.emoji, r.group, r.label, r.text)
	}
	e.Send(b.String())
	return nil
}

// matchLevel picks the first level whose threshold matches the pct; level
// lists are ordered as descending percentage thresholds with the fallback
// (no at_least_pct) last — e.g. [98 ✅ healthy, 95 ⚠️ warning, 🚨 critical]:
// >=98 healthy, 95-97 warning, <95 falls through to critical.
func matchLevel(levels []config.Level, pct int) (string, string) {
	fallbackEmoji, fallbackText := "🔴", "down"
	for _, l := range levels {
		if l.AtLeastPct == nil {
			return l.Emoji, l.Text
		}
		if pct >= *l.AtLeastPct {
			return l.Emoji, l.Text
		}
		fallbackEmoji, fallbackText = l.Emoji, l.Text
	}
	return fallbackEmoji, fallbackText
}

// humanWindow renders a digest window for display ("last 24h", "last 7d",
// "last 6h", "last 30m").
func humanWindow(d time.Duration) string {
	seconds := int64(d.Seconds())
	switch {
	case seconds >= 86400 && seconds%86400 == 0:
		return fmt.Sprintf("last %dd", seconds/86400)
	case seconds >= 3600:
		return fmt.Sprintf("last %dh", seconds/3600)
	case seconds >= 60:
		return fmt.Sprintf("last %dm", seconds/60)
	default:
		return fmt.Sprintf("last %ds", seconds)
	}
}
