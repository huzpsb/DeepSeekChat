package model

import "testing"

// Empty prompt/command resolve to the shipped defaults — an unset knob
// must never silently disable the corresponding gaslighting branch.
func TestEffectiveGaslighting_Defaults(t *testing.T) {
	cfg := &MCPConfig{}
	g := cfg.EffectiveGaslighting()
	if g.Prompt != DefaultGaslightingPrompt {
		t.Errorf("prompt: got %q, want default %q", g.Prompt, DefaultGaslightingPrompt)
	}
	if g.Command != DefaultGaslightingCommand {
		t.Errorf("command: got %q, want default %q", g.Command, DefaultGaslightingCommand)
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

// Whitespace-only values count as unset.
func TestEffectiveGaslighting_BlankMeansDefault(t *testing.T) {
	cfg := &MCPConfig{Gaslighting: GaslightingConfig{Prompt: "   ", Command: "\t"}}
	g := cfg.EffectiveGaslighting()
	if g.Prompt != DefaultGaslightingPrompt || g.Command != DefaultGaslightingCommand {
		t.Errorf("blank values must fall back to defaults, got %+v", g)
	}
}

func TestNormalizeGaslighting(t *testing.T) {
	cfg := &MCPConfig{}
	if !cfg.NormalizeGaslighting() {
		t.Fatalf("first normalization of a zero config must report change")
	}
	if cfg.Gaslighting.Prompt != DefaultGaslightingPrompt || cfg.Gaslighting.Command != DefaultGaslightingCommand {
		t.Fatalf("normalization must materialize defaults, got %+v", cfg.Gaslighting)
	}
	if cfg.NormalizeGaslighting() {
		t.Fatalf("second normalization must be a no-op")
	}
	if cfg.Gaslighting.Enabled {
		t.Fatalf("normalization must not enable the feature")
	}
}
