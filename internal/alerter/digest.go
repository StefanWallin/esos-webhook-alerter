package alerter

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/StefanWallin/esos-webhook-alerter/internal/config"
)

// Digest renders and posts the daily stoplight message. Every check row is
// effectively a configurable "search": the uptime ratio of that check over
// its digest window, matched against the emoji levels resolved with the
// documented precedence (probe > group > global).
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

	var b strings.Builder
	b.WriteString(fmt.Sprintf("🗓️ Daily uptime — %s — [%s]",
		e.Now().In(loc).Format("2006-01-02 15:04"), e.Cfg.Monitor.Source))

	for _, g := range e.Cfg.Groups {
		type row struct{ emoji, label, text string }
		rows := make([]row, 0, len(g.Probes))
		for _, p := range g.Probes {
			id := p.EffectiveID(g)
			st, hasData := stats[id]
			if !hasData || st.Total == 0 {
				rows = append(rows, row{
					emoji: e.Cfg.Monitor.Digest.NoDataEmoji,
					label: p.DisplayLabel(),
					text:  "no data",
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
			rows = append(rows, row{emoji: emoji, label: p.DisplayLabel(), text: text})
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

// matchLevel picks the first level whose threshold matches the pct. The
// last level without at_least_pct is the fallback (e.g. "down").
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
