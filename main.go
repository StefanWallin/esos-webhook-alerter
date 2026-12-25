// Command esos-webhook-alerter consumes the uptime history written by the
// data recorder (OpenSearch index or JSONL file) and drives Discord
// notifications: down/recovery with blip suppression and cooldown reminders,
// plus the daily 07:00 stoplight digest. It performs no probing itself.
//
// usage:
//
//	esos-webhook-alerter [--config FILE] [run|cycle|digest|validate]
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/StefanWallin/esos-webhook-alerter/internal/alerter"
	"github.com/StefanWallin/esos-webhook-alerter/internal/config"
	"github.com/StefanWallin/esos-webhook-alerter/internal/history"
)

var version = "dev" // set at build time via -ldflags

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cfgPath, mode, err := parseArgs(args)
	if err != nil {
		return err
	}
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := cfg.LoadTopology(); err != nil {
		return err // shared probes topology (same file as the recorder)
	}
	webhook, err := resolveWebhookURL(featuredWebhookPath(cfg))
	if err != nil {
		return err
	}
	if err := cfg.ValidateWebhook(webhookEnv()); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	engine := buildEngine(cfg, webhook)

	switch mode {
	case "validate":
		fmt.Printf("config OK — %d checks across %d groups (version %s)\n",
			len(cfg.Checks()), len(cfg.Groups), version)
		for _, c := range cfg.Checks() {
			fmt.Printf("  %s [%s] %s\n", c.ID, c.GroupLabel, c.Label)
		}
		return nil
	case "digest":
		return engine.Digest(ctx)
	case "cycle":
		return engine.Cycle(ctx)
	case "run", "":
		return loop(ctx, engine, cfg)
	default:
		return fmt.Errorf("unknown mode %q (want run, cycle, digest or validate)", mode)
	}
}

func loop(ctx context.Context, engine *alerter.Engine, cfg *config.Config) error {
	for {
		if err := engine.Cycle(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "cycle:", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(cfg.Monitor.PollSeconds) * time.Second):
		}
	}
}

// buildEngine selects the history source: OpenSearch when monitor.es is
// configured (ES-mode secrets: UPM_ES_USER / UPM_ES_PASSWORD — see README),
// otherwise the JSONL history file from monitor.history_file.
func buildEngine(cfg *config.Config, webhook string) *alerter.Engine {
	var src history.Source
	if cfg.Monitor.ES != nil {
		src = history.ES{
			URL:      cfg.Monitor.ES.URL,
			Index:    cfg.Monitor.ES.Index,
			Insecure: cfg.Monitor.ES.Insecure,
			User:     os.Getenv("UPM_ES_USER"),
			Password: os.Getenv("UPM_ES_PASSWORD"),
		}
	} else {
		src = history.JSONL{Path: cfg.Monitor.HistoryFile}
	}
	engine := &alerter.Engine{
		Cfg:      cfg,
		Now:      time.Now,
		Source:   src,
		StateDir: cfg.Monitor.StateDir,
	}
	// fail-loud no-op logger: webhook misconfigurations must show in logs
	engine.Send = func(msg string) {
		if webhook == "" {
			fmt.Fprintf(os.Stderr, "[webhook unset] would send: %s\n", msg)
			return
		}
		if err := alerter.PostWebhook(webhook, msg); err != nil {
			fmt.Fprintf(os.Stderr, "webhook error: %v\n", err)
		}
	}
	return engine
}

// featuredWebhookPath resolves the webhook secret: explicit config path >
// UPM_WEBHOOK_FILE env. The URL itself lives in the secret file, never here.
func featuredWebhookPath(cfg *config.Config) string {
	if cfg.Monitor.Webhook.Path != "" {
		return cfg.Monitor.Webhook.Path
	}
	return os.Getenv("UPM_WEBHOOK_FILE")
}

// resolveWebhookURL loads the Discord webhook URL from the secret file the
// config points at (monitor.webhook.path / UPM_WEBHOOK_FILE): the file
// CONTENT is the URL. Failing here is intentional — a silently unsendable
// webhook is far worse than a boot error.
func resolveWebhookURL(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	raw, err := os.ReadFile(path) //nolint:gosec // operator-configured secret path, not a build-time constant
	if err != nil {
		return "", fmt.Errorf("read webhook secret %s: %w", path, err)
	}
	url := strings.TrimSpace(string(raw))
	if url == "" {
		return "", fmt.Errorf("webhook secret %s is empty", path)
	}
	if !strings.HasPrefix(url, "https://discord.com/api/webhooks/") && !strings.HasPrefix(url, "https://discordapp.com/api/webhooks/") {
		return "", fmt.Errorf("webhook secret %s does not contain a Discord webhook URL", path)
	}
	return url, nil
}

func webhookEnv() string { return os.Getenv("UPM_WEBHOOK_FILE") }

// parseArgs resolves mode and config path. Flags > env > defaults.
func parseArgs(args []string) (string, string, error) {
	cfgPath := os.Getenv("UPM_CONFIG")
	if cfgPath == "" {
		cfgPath = "alerter-config.yaml"
	}
	mode := os.Getenv("UPM_MODE")
	if mode == "" {
		mode = "run"
	}
	i := 0
	for i < len(args) {
		switch a := args[i]; a {
		case "--config", "-c":
			if i+1 >= len(args) {
				return "", "", errors.New("--config requires a value")
			}
			cfgPath = args[i+1]
			i += 2
		case "--version", "-v":
			return "", "", fmt.Errorf("esos-webhook-alerter version %s", version)
		case "--help", "-h":
			usage()
			os.Exit(0)
		case "run", "cycle", "digest", "validate":
			mode = a
			i++
		default:
			return "", "", fmt.Errorf("unexpected argument %q", a)
		}
	}
	if !strings.Contains(strings.Join(os.Args, " "), "--config") && cfgPath == "" {
		return "", "", errors.New("no config path")
	}
	return cfgPath, mode, nil
}

func usage() {
	fmt.Print(`usage: esos-webhook-alerter [--config FILE] [run|cycle|digest|validate]

modes:
  run      poll the recorded history forever (default)
  cycle    evaluate exactly one poll and exit (systemd timers)
  digest   post the daily 24h stoplight message and exit
  validate parse the config and print the alertable checks

environment:
  UPM_CONFIG         config file path (default alerter-config.yaml)
  UPM_MODE           mode when no positional mode is given
  UPM_ES_USER        required when monitor.es is configured
  UPM_ES_PASSWORD    required when monitor.es is configured
  UPM_WEBHOOK_FILE   fallback for the Discord webhook secret path

The webhook URL itself lives in a secret (k8s Secret or root-only file). The
config only declares the secret name/key and the in-pod mount path.
`)
}
