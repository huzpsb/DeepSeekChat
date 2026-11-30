package model

import "testing"

// An empty prompt resolves to the shipped default — an unset knob must
// never silently disable the loop branch. The command stays VERBATIM:
// empty is the deliberate "process self-termination" selector.
func TestEffectiveGaslighting_Defaults(t *testing.T) {
	cfg := &MCPConfig{}
	g := cfg.EffectiveGaslighting()
	if g.Prompt != DefaultGaslightingPrompt {
		t.Errorf("prompt: got %q, want default %q", g.Prompt, DefaultGaslightingPrompt)
	}
	if g.Command != "" {
		t.Errorf("command: got %q, want empty (self-kill selector, never backfilled)", g.Command)
	}
	if g.Enabled {
		t.Errorf("gaslighting must default to disabled")
	}
}

func TestEffectiveGaslighting_Explicit(t *testing.T) {
	cfg := &MCPConfig{Gaslighting: GaslightingConfig{
		Enabled: true,
		Prompt:  "keep working",
		BaseDir: "./proj",
		Command: "poweroff",
	}}
	g := cfg.EffectiveGaslighting()
	if !g.Enabled || g.Prompt != "keep working" || g.BaseDir != "./proj" || g.Command != "poweroff" {
		t.Errorf("explicit config must survive resolution, got %+v", g)
	}
}

// Whitespace-only prompt counts as unset; a whitespace-only command is the
// self-kill selector just like "".
func TestEffectiveGaslighting_BlankSemantics(t *testing.T) {
	cfg := &MCPConfig{Gaslighting: GaslightingConfig{Prompt: "   ", Command: "\t"}}
	g := cfg.EffectiveGaslighting()
	if g.Prompt != DefaultGaslightingPrompt {
		t.Errorf("blank prompt must fall back to the default, got %q", g.Prompt)
	}
	if g.Command != "\t" {
		t.Errorf("blank command must stay verbatim, got %q", g.Command)
	}
}

func TestNormalizeGaslighting(t *testing.T) {
	cfg := &MCPConfig{Gaslighting: GaslightingConfig{Command: ""}}
	if !cfg.NormalizeGaslighting() {
		t.Fatalf("first normalization of a zero config must report change")
	}
	if cfg.Gaslighting.Prompt != DefaultGaslightingPrompt {
		t.Fatalf("normalization must materialize the default prompt, got %q", cfg.Gaslighting.Prompt)
	}
	if cfg.NormalizeGaslighting() {
		t.Fatalf("second normalization must be a no-op")
	}
	// The self-kill selector must survive reloads untouched: the loader
	// must never paper an explicitly cleared command over with the
	// default.
	if cfg.Gaslighting.Command != "" {
		t.Fatalf("normalization must not touch the command, got %q", cfg.Gaslighting.Command)
	}
	if cfg.Gaslighting.Enabled {
		t.Fatalf("normalization must not enable the feature")
	}
}
