package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/StefanWallin/esos-webhook-alerter/internal/config"
)

// buildEngine must wire every callback the Engine callbacks on: a nil Now
// or Send panics on the first cycle (production regression 2026-12-15).
func TestBuildEngineWiring(t *testing.T) {
	cfg := &config.Config{}
	cfg.Monitor.HistoryFile = filepath.Join(t.TempDir(), "history.jsonl")
	cfg.Monitor.StateDir = t.TempDir()
	cfg.Groups = []config.Group{{
		Name:    "g",
		Label:   "G",
		Address: "127.0.0.1",
		Probes:  []config.Probe{{Type: "ssh-server"}},
	}}
	if err := cfg.LoadTopology(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	e := buildEngine(cfg, "")
	if e.Now == nil {
		t.Fatal("engine.Now must default to time.Now")
	}
	if e.Send == nil {
		t.Fatal("engine.Send must be wired")
	}
	if e.Cycle(context.Background()) == nil {
		t.Log("cycle over empty history completed without errors")
	}
}
