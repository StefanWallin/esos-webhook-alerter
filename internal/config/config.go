// Package config loads the shared uptime configuration format. The alerter
// consumes the same YAML documents as the data recorder (esos-recorder):
// monitor + groups with probe declarations. Probe types are only used here
// for stable ids and display labels — the alerter executes nothing.
package config

import (
	"errors"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// Config is the top level configuration document (same shape as the
// recorder's).
type Config struct {
	Monitor Monitor `yaml:"monitor"`
	Groups  []Group `yaml:"groups"`
}

// Monitor holds global settings. The alerter uses the OpenSearch data
// source, the alert policy and the webhook wiring; it ignores recorder-only
// fields like interval_seconds (it has its own poll cadence).
type Monitor struct {
	Source            string    `yaml:"source"`
	IntervalSeconds   int       `yaml:"interval_seconds"`
	PollSeconds       int       `yaml:"poll_seconds"` // alerter cadence; defaults to interval
	AlertAfterSeconds int       `yaml:"alert_after_seconds"`
	CooldownSeconds   int       `yaml:"cooldown_seconds"`
	StateDir          string    `yaml:"state_dir"`
	Digest            DigestCfg `yaml:"digest"`
	ES                *ES       `yaml:"es"`
	HistoryFile       string    `yaml:"history_file"` // JSONL source when no es is configured

	// Webhook configures where the Discord webhook secret is found. The
	// binary reads the secret from the mounted path (never from this file).
	Webhook Webhook `yaml:"webhook"`
}

// Webhook points at the Discord webhook secret. In Kubernetes, the
// deployment mounts secret `name`/key `key` at `path`; that path is what
// the alerter reads. Locally, path may point at any root-only file.
type Webhook struct {
	SecretName string `yaml:"secret_name"`
	SecretKey  string `yaml:"secret_key"`
	Path       string `yaml:"path"`
}

// DigestCfg controls the daily stoplight digest.
type DigestCfg struct {
	Timezone  string `yaml:"timezone"`
	GreenPct  int    `yaml:"green_pct"`
	YellowPct int    `yaml:"yellow_pct"`
}

// ES points at the OpenSearch backend where the recorder writes.
type ES struct {
	URL      string `yaml:"url"`
	Index    string `yaml:"index"`
	Insecure bool   `yaml:"insecure"`
}

// Group mirrors the recorder's group: stable name + display label. The
// probes only matter for their stable ids, labels and display grouping.
type Group struct {
	Name    string `yaml:"name"`
	Label   string `yaml:"label"`
	Probes  []Probe
	Address string `yaml:"address"`
}

// Probe declares a check; the alerter uses its id and label.
// For the underlying type reference see the recorder repository.
type Probe struct {
	Type  string `yaml:"type"`
	ID    string `yaml:"id"`
	Label string `yaml:"label"`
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
	switch ProbeType(p.Type) {
	case TypeSSH:
		return "ssh-server"
	case TypeK8SAPI:
		return "k8s-api"
	case TypeHTTP:
		return "HTTP"
	case TypeTCP:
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

// LoadConfig reads and validates the YAML config at path.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate checks required fields and applies defaults.
func (c *Config) Validate() error {
	if c.Monitor.Source == "" {
		c.Monitor.Source = "uptime"
	}
	if c.Monitor.PollSeconds <= 0 {
		if c.Monitor.IntervalSeconds > 0 {
			c.Monitor.PollSeconds = c.Monitor.IntervalSeconds
		} else {
			c.Monitor.PollSeconds = 60
		}
	}
	if c.Monitor.AlertAfterSeconds <= 0 {
		c.Monitor.AlertAfterSeconds = 300
	}
	if c.Monitor.CooldownSeconds <= 0 {
		c.Monitor.CooldownSeconds = 900
	}
	if c.Monitor.StateDir == "" {
		c.Monitor.StateDir = "/var/lib/esos-webhook-alerter"
	}
	if c.Monitor.Digest.Timezone == "" {
		c.Monitor.Digest.Timezone = "UTC"
	}
	if c.Monitor.Digest.GreenPct == 0 {
		c.Monitor.Digest.GreenPct = 99
	}
	if c.Monitor.Digest.YellowPct == 0 {
		c.Monitor.Digest.YellowPct = 95
	}
	if c.Monitor.ES != nil && c.Monitor.ES.Index == "" {
		c.Monitor.ES.Index = "uptime-monitor"
	}
	if c.Monitor.Webhook.SecretName != "" && c.Monitor.Webhook.SecretKey == "" {
		c.Monitor.Webhook.SecretKey = "discord-webhook"
	}
	return nil
}

// SecretContractError is returned when webhook secret wiring is incomplete.
var ErrWebhookSecretIncomplete = errors.New("alerter: webhook secret wiring incomplete")

// ValidateWebhook checks that the webhook secret wiring is coherent: a path
// is available (explicit, default, or env fallback UPM_WEBHOOK_FILE).
func (c *Config) ValidateWebhook(pathFromEnv string) error {
	if c.Monitor.Webhook.Path != "" || pathFromEnv != "" {
		return nil
	}
	return fmt.Errorf("%w: set monitor.webhook.path in the config or UPM_WEBHOOK_FILE in the environment (the Discord webhook URL itself lives in the secret, never in this file)", ErrWebhookSecretIncomplete)
}
