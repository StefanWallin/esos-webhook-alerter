// Package config loads the esos-webhook-alerter YAML configuration.
//
// Probe topology (groups + probes) is SHARED with the data recorder and
// lives in its own file (monitor.probes_file, or inline `groups:` for
// self-contained configs). Everything else — poll cadence, alert windows,
// digest levels, webhook wiring — is distinct to this binary.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Config is the top level alerter configuration document.
type Config struct {
	Monitor Monitor `yaml:"monitor"`
	// Groups is the topology embedded inline (optional when
	// monitor.probes_file points at the shared probes file).
	Groups []Group `yaml:"groups"`

	baseDir string
}

// Monitor holds the alerter's distinct behaviour.
type Monitor struct {
	Source      string  `yaml:"source"`
	PollSeconds int     `yaml:"poll_seconds"`
	ProbesFile  string  `yaml:"probes_file"` // shared probe topology
	StateDir    string  `yaml:"state_dir"`
	ES          *ES     `yaml:"es"`           // history source: OpenSearch...
	HistoryFile string  `yaml:"history_file"` // ... or the recorder's JSONL
	Webhook     Webhook `yaml:"webhook"`
	Alerts      Alerts  `yaml:"alerts"`
	Digest      Digest  `yaml:"digest"`
}

// ES points at the OpenSearch backend where the recorder writes.
type ES struct {
	URL      string `yaml:"url"`
	Index    string `yaml:"index"`
	Insecure bool   `yaml:"insecure"`
}

// Webhook wires the Discord webhook secret. The URL itself lives in the
// secret (never in this file): in Kubernetes the deployment mounts secret
// `name`/key `key` at `path`; locally path may be any root-only file.
type Webhook struct {
	SecretName string `yaml:"secret_name"`
	SecretKey  string `yaml:"secret_key"`
	Path       string `yaml:"path"`
}

// Alerts is the alert policy in human terms:
//   - grace_period: outages shorter than this are never alerted
//     (this replaces what people would call the "blip window")
//   - reminder_every: cadence of the "still DOWN" reminders
type Alerts struct {
	GracePeriod   string `yaml:"grace_period"`
	ReminderEvery string `yaml:"reminder_every"`
}

// Digest controls the daily stoplight: window + emoji levels. The level
// list is ordered; the first level whose at_least_pct matches the uptime
// ratio wins. Overrides can be attached per group/probe in the shared
// probes file (see Group.Levels / Probe.Levels and the helpers below).
type Digest struct {
	Timezone    string  `yaml:"timezone"`
	Window      string  `yaml:"window"`        // e.g. 24h
	NoDataEmoji string  `yaml:"no_data_emoji"` // shown when a check has no data
	Levels      []Level `yaml:"levels"`        // global baseline levels
}

// Level is one stoplight step. AtLeastPct optional on the last entry (the
// fallback). Text is an optional human suffix, e.g. "healthy".
type Level struct {
	AtLeastPct *int   `yaml:"at_least_pct"`
	Emoji      string `yaml:"emoji"`
	Text       string `yaml:"text,omitempty"`
}

// Group mirrors the recorder's group (shared probes file).
type Group struct {
	Name    string  `yaml:"name"`
	Label   string  `yaml:"label"`
	Address string  `yaml:"address"`
	Probes  []Probe `yaml:"probes"`
	Levels  []Level `yaml:"levels"` // optional per-group level override
	Window  string  `yaml:"window"` // optional per-group digest window ("7d")
}

// Probe declares a check; the alerter only uses its identity/labels, plus
// the optional presentation overrides.
type Probe struct {
	Type   string  `yaml:"type"`
	ID     string  `yaml:"id"`
	Label  string  `yaml:"label"`
	Levels []Level `yaml:"levels"` // optional per-probe level override
	Window string  `yaml:"window"` // optional per-probe digest window
}

// EffectiveID returns the same stable id the recorder derives: an explicit
// id wins verbatim, otherwise group name + default suffix per type.
func (p Probe) EffectiveID(g Group) string {
	if p.ID != "" {
		return p.ID
	}
	return g.Name + "-" + DefaultSuffix(p.Type)
}

// DisplayLabel returns the human label for alerts (explicit label > type
// default).
func (p Probe) DisplayLabel() string {
	if p.Label != "" {
		return p.Label
	}
	switch t := p.Type; t {
	case "ssh-server":
		return "ssh-server"
	case "k8s-api":
		return "k8s-api"
	case "http":
		return "HTTP"
	case "tcp":
		return "TCP"
	}
	return p.Type
}

// Checks expands groups into the alertable check list (id + labels). Order
// is stable and follows the config.
func (c *Config) Checks() []Check {
	var out []Check
	for _, g := range c.Groups {
		for _, p := range g.Probes {
			out = append(out, Check{
				ID:         p.EffectiveID(g),
				GroupName:  g.Name,
				GroupLabel: g.Label,
				Label:      p.DisplayLabel(),
			})
		}
	}
	return out
}

// Check is one alertable identity.
type Check struct {
	ID         string
	GroupName  string
	GroupLabel string
	Label      string
}

// ProbeRef resolves the original probe + group for presentation overrides.
func (c *Config) ProbeRef(id string) (Probe, Group, bool) {
	for _, g := range c.Groups {
		for _, p := range g.Probes {
			if p.EffectiveID(g) == id {
				return p, g, true
			}
		}
	}
	return Probe{}, Group{}, false
}

// LoadConfig reads and validates the YAML config at path.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied config path
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	cfg.baseDir = filepath.Dir(path)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// LoadTopology merges the group topology from the shared probes file
// (monitor.probes_file) or the inline groups key. Inline wins when both are
// present (documented: prefer the shared file).
func (c *Config) LoadTopology() error {
	if len(c.Groups) > 0 {
		return nil
	}
	if c.Monitor.ProbesFile == "" {
		return fmt.Errorf("no probe topology: set monitor.probes_file (shared file) or inline groups")
	}
	probesPath := c.Monitor.ProbesFile
	if !filepath.IsAbs(probesPath) && c.baseDir != "" {
		probesPath = filepath.Join(c.baseDir, probesPath)
	}
	raw, err := os.ReadFile(probesPath) // #nosec G304 -- operator-supplied probes path (git/configmap owned)
	if err != nil {
		return fmt.Errorf("read probes file: %w", err)
	}
	var doc struct {
		Groups []Group `yaml:"groups"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse %s: %w", probesPath, err)
	}
	c.Groups = doc.Groups
	return nil
}

// ErrWebhookSecretIncomplete is returned when webhook secret wiring is
// incomplete.
var ErrWebhookSecretIncomplete = errors.New("alerter: webhook secret wiring incomplete")

// Validate checks required fields and applies defaults.
func (c *Config) Validate() error {
	if c.Monitor.Source == "" {
		c.Monitor.Source = "uptime"
	}
	if c.Monitor.PollSeconds <= 0 {
		c.Monitor.PollSeconds = 60
	}
	if c.Monitor.StateDir == "" {
		c.Monitor.StateDir = "/var/lib/esos-webhook-alerter"
	}
	if _, err := c.GracePeriod(); err != nil {
		return err
	}
	if _, err := c.ReminderEvery(); err != nil {
		return err
	}
	if _, _, err := c.DigestWindow(); err != nil {
		return err
	}
	if c.Monitor.Digest.Timezone == "" {
		c.Monitor.Digest.Timezone = "UTC"
	}
	if c.Monitor.Digest.NoDataEmoji == "" {
		c.Monitor.Digest.NoDataEmoji = "⚪"
	}
	if len(c.Monitor.Digest.Levels) == 0 {
		c.Monitor.Digest.Levels = DefaultLevels()
	}
	if c.Monitor.Webhook.SecretName != "" && c.Monitor.Webhook.SecretKey == "" {
		c.Monitor.Webhook.SecretKey = "discord-webhook"
	}
	return nil
}

// ValidateWebhook checks that the webhook secret wiring is coherent: a path
// is available (explicit, default, or env fallback UPM_WEBHOOK_FILE). The
// URL itself lives in the secret, never in this file.
func (c *Config) ValidateWebhook(pathFromEnv string) error {
	if c.Monitor.Webhook.Path != "" || pathFromEnv != "" {
		return nil
	}
	return fmt.Errorf("%w: set monitor.webhook.path in the config or UPM_WEBHOOK_FILE in the environment (the Discord webhook URL itself lives in the secret, never in this file)", ErrWebhookSecretIncomplete)
}

// DefaultLevels is the standard severity scheme applied when no levels are
// configured anywhere: <95 % critical, <98 % warning, else healthy —
// matching the severity language of banana's 09:00 update digest. Levels
// are first-match (descending thresholds), the last entry is the fallback.
func DefaultLevels() []Level {
	p95, p98 := 95, 98
	return []Level{
		{AtLeastPct: &p98, Emoji: "✅", Text: "healthy"},
		{AtLeastPct: &p95, Emoji: "⚠️", Text: "warning"},
		{Emoji: "🚨", Text: "critical"},
	}
}
