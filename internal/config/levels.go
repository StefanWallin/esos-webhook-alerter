package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// GracePeriod returns the minimum outage duration before alerting
// (the renamed "blip window"). Default 5m.
func (c *Config) GracePeriod() (time.Duration, error) {
	s := strings.TrimSpace(c.Monitor.Alerts.GracePeriod)
	if s == "" {
		return 5 * time.Minute, nil
	}
	return ParseWindow(s)
}

// ReminderEvery returns the "still DOWN" reminder cadence. Default 15m.
func (c *Config) ReminderEvery() (time.Duration, error) {
	s := strings.TrimSpace(c.Monitor.Alerts.ReminderEvery)
	if s == "" {
		return 15 * time.Minute, nil
	}
	return ParseWindow(s)
}

// DigestWindow returns the global digest window. Default 24h.
func (c *Config) DigestWindow() (string, time.Duration, error) {
	s := strings.TrimSpace(c.Monitor.Digest.Window)
	if s == "" {
		s = "24h"
	}
	d, err := ParseWindow(s)
	return s, d, err
}

// ParseWindow parses a human window expression: Go durations (30m, 2h,
// 750ms) plus a days suffix (7d).
func ParseWindow(s string) (time.Duration, error) {
	if d, err := time.ParseDuration(s); err == nil {
		return d, nil
	}
	if strings.HasSuffix(s, "d") {
		days, err := strconv.ParseFloat(strings.TrimSuffix(s, "d"), 64)
		if err == nil && days > 0 {
			return time.Duration(days * 24 * float64(time.Hour)), nil
		}
	}
	return 0, fmt.Errorf("cannot parse window %q (want e.g. 30m, 6h, 24h or 7d)", s)
}

// LevelsFor resolves the emoji levels for one check id with the documented
// precedence: probe override (shared probes file) > group override >
// alerter global baseline.
func (c *Config) LevelsFor(id string) []Level {
	p, g, found := c.ProbeRef(id)
	_ = p
	if found && len(g.Probes) > 0 {
		for _, pr := range g.Probes {
			if pr.EffectiveID(g) == id {
				if len(pr.Levels) > 0 {
					return pr.Levels
				}
				break // found the probe; group level is the next candidate
			}
		}
		if len(g.Levels) > 0 {
			return g.Levels
		}
	}
	return c.Monitor.Digest.Levels
}

// WindowFor resolves the digest window for one check id with precedence:
// probe > group > global digest window. Returns the human string and its
// duration.
func (c *Config) WindowFor(id string) (string, time.Duration, error) {
	global, gd, err := c.DigestWindow()
	if err != nil {
		return "", 0, err
	}
	p, g, found := c.ProbeRef(id)
	if found {
		if p.Window != "" {
			d, err := ParseWindow(p.Window)
			return p.Window, d, err
		}
		if g.Window != "" {
			d, err := ParseWindow(g.Window)
			return g.Window, d, err
		}
	}
	return global, gd, nil
}
