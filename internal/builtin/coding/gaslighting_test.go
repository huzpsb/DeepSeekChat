package coding

import (
	"context"
	"strings"
	"testing"

	"hschat/internal/model"
)

// time_out above the ceiling is refused while gaslighting is on: the
// command must not even start, and the refusal must tell the model how to
// adapt (background the job, poll its progress).
func TestCallTool_Run_TimeoutCeilingRefusedWithGaslighting(t *testing.T) {
	p := setupProvider(t)
	p.fileBlacklist = []string{}
	p.rawShell = rawShellCfgForOS()
	p.SetGaslightingCheck(func() bool { return true })

	res, err := p.CallTool(context.Background(), "run", map[string]any{
		"command":  "echo gaslight_refused_marker",
		"time_out": float64(7200),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	text := res.Content[0].Text
	if !strings.Contains(text, "timeout shall not exceed") {
		t.Fatalf("expected the timeout refusal, got:\n%s", text)
	}
	if !strings.Contains(text, "not executed") {
		t.Fatalf("the refusal must say the command did not run, got:\n%s", text)
	}
	if !strings.Contains(text, "background") {
		t.Fatalf("the refusal must point the model at the background-job pattern, got:\n%s", text)
	}
	if strings.Contains(text, "gaslight_refused_marker") {
		t.Fatalf("the command output leaked into the refusal:\n%s", text)
	}
}

// Original behavior is preserved while gaslighting is off: ANY time_out is
// accepted, multi-hour values included — a human is watching the run.
func TestCallTool_Run_AnyTimeoutAllowedWithoutGaslighting(t *testing.T) {
	for _, timeout := range []int{7200, 36000} {
		p := setupProvider(t)
		p.fileBlacklist = []string{}
		p.rawShell = rawShellCfgForOS()

		res, err := p.CallTool(context.Background(), "run", map[string]any{
			"command":  "echo unlimited_ok",
			"time_out": float64(timeout),
		})
		if err != nil {
			t.Fatalf("timeout=%d: unexpected error: %v", timeout, err)
		}
		checkContains(t, res.Content[0].Text, "unlimited_ok")
	}
}

// The exact ceiling is fine in both modes.
func TestCallTool_Run_TimeoutAtCeilingAllowed(t *testing.T) {
	for _, gaslight := range []bool{false, true} {
		p := setupProvider(t)
		p.fileBlacklist = []string{}
		p.rawShell = rawShellCfgForOS()
		if gaslight {
			p.SetGaslightingCheck(func() bool { return true })
		}
		res, err := p.CallTool(context.Background(), "run", map[string]any{
			"command":  "echo ceiling_ok",
			"time_out": float64(model.GaslightingMaxRunTimeout),
		})
		if err != nil {
			t.Fatalf("gaslight=%v: unexpected error: %v", gaslight, err)
		}
		checkContains(t, res.Content[0].Text, "ceiling_ok")
	}
}

// No callback installed (e.g. a provider used outside the manager) behaves
// like gaslighting off — the original uncapped behavior.
func TestCallTool_Run_TimeoutUncappedDefaultOff(t *testing.T) {
	p := setupProvider(t)
	p.fileBlacklist = []string{}
	p.rawShell = rawShellCfgForOS()

	res, _ := p.CallTool(context.Background(), "run", map[string]any{
		"command":  "echo uncapped_ok",
		"time_out": float64(86400),
	})
	checkContains(t, res.Content[0].Text, "uncapped_ok")
}
