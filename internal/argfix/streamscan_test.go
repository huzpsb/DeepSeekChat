package argfix

import (
	"encoding/json"
	"testing"

	"hschat/internal/model"
)

func scanTool() *model.ToolDef {
	return &model.ToolDef{
		Name: "run",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{"type": "string"},
				"files":   map[string]any{"type": "array"},
			},
			"required": []any{"command"},
		},
	}
}

// The core case: an unknown top-level key is reported the moment its ':'
// arrives, with the cut point for finalization.
func TestArgNameScanner_UnknownKeyReported(t *testing.T) {
	for _, tc := range []struct {
		args string
		key  string
	}{
		{`{"command1":`, "command1"},
		{`{"command": "ls", "command1":`, "command1"},
		{`{"command": "ls", "files": [], "zzz":`, "zzz"},
	} {
		s := NewArgNameScanner(scanTool())
		key, end, doomed := s.Feed(tc.args)
		if !doomed || key != tc.key {
			t.Fatalf("args=%q: expected key %q doomed, got key=%q doomed=%v", tc.args, tc.key, key, doomed)
		}
		final := tc.args[:end] + "null}"
		if !json.Valid([]byte(final)) {
			t.Fatalf("args=%q: finalized args %q are not valid JSON", tc.args, final)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(final), &m); err != nil {
			t.Fatalf("finalized args do not unmarshal: %v", err)
		}
		if _, ok := m[tc.key]; !ok {
			t.Fatalf("finalized args %q must keep the offending key %q", final, tc.key)
		}
	}
}

// Known names (properties and aliases) never report, in any order.
func TestArgNameScanner_KnownAndAliasKeys(t *testing.T) {
	tool := scanTool()
	tool.ArgAliases = map[string][]string{"command": {"cmd", "shell_command"}}
	for _, args := range []string{
		`{"command": "ls"`,
		`{"cmd": "ls"`,
		`{"shell_command": "ls", "files": [`,
		`{"files": [{"path": "x"}], "command": "y"`,
		`{"command": "command1"`, // a VALUE equal to a bad name: no ':' follows
	} {
		s := NewArgNameScanner(tool)
		if _, _, doomed := s.Feed(args); doomed {
			t.Fatalf("args=%q: reported doomed but every name is known", args)
		}
	}
}

// Keys of nested objects/arrays belong to the value's own schema, not to
// the tool: they must never trigger a report.
func TestArgNameScanner_NestedKeysIgnored(t *testing.T) {
	s := NewArgNameScanner(scanTool())
	if _, _, doomed := s.Feed(`{"files": [{"command1": "x", "nested": {"command2": 1}], "command": "y"}`); doomed {
		t.Fatal("nested keys must not be reported")
	}
}

// Keys split across chunk boundaries must still be detected: the parse
// state (open string, pending key) persists between Feed calls. Feed
// takes the accumulated text (as the engine receives it), so each call
// adds one chunk to the buffer.
func TestArgNameScanner_ChunkedFeed(t *testing.T) {
	s := NewArgNameScanner(scanTool())
	buf := ""
	for _, chunk := range []string{`{"comm`, `and1`, `":`, ` "if ("`} {
		buf += chunk
		if key, _, doomed := s.Feed(buf); doomed {
			// the scanner must only fire once the ':' confirms the name
			if key != "command1" {
				t.Fatalf("chunk %q: unexpected report for key %q", chunk, key)
			}
			if chunk != `":` {
				t.Fatalf("chunk %q: report must arrive exactly with the ':' chunk", chunk)
			}
			return
		}
	}
	t.Fatal("chunked key was never reported")
}

// Whitespace between key and colon must not lose the pending key.
func TestArgNameScanner_SpaceBeforeColon(t *testing.T) {
	s := NewArgNameScanner(scanTool())
	if key, _, doomed := s.Feed(`{"command1"   :`); !doomed || key != "command1" {
		t.Fatalf("expected command1, got key=%q doomed=%v", key, doomed)
	}
}

// A key containing a JSON escape is never reported (conservative).
func TestArgNameScanner_EscapedKeyIgnored(t *testing.T) {
	s := NewArgNameScanner(scanTool())
	if _, _, doomed := s.Feed(`{"comm\u0031":`); doomed {
		t.Fatal("escaped key must not be reported")
	}
}

// Tools without a properties object cannot prove any name invalid —
// validateArgs skips its unknown-key check for them too.
func TestArgNameScanner_NoPropertiesNeverReports(t *testing.T) {
	for _, tool := range []*model.ToolDef{
		nil,
		{Name: "x"},
		{Name: "x", InputSchema: "not a map"},
		{Name: "x", InputSchema: map[string]any{"type": "object"}},
		{Name: "x", InputSchema: map[string]any{"type": "object", "properties": "not a map"}},
	} {
		s := NewArgNameScanner(tool)
		if _, _, doomed := s.Feed(`{"whatever": "x", "else":`); doomed {
			t.Fatalf("tool %+v: must never report without properties", tool)
		}
	}
}

// A root that is not an object cannot have keys; nothing is reported.
func TestArgNameScanner_NonObjectRootIgnored(t *testing.T) {
	s := NewArgNameScanner(scanTool())
	if _, _, doomed := s.Feed(`["command1", "x"`); doomed {
		t.Fatal("array root must not be reported at the key level")
	}
}

// Defensive restart: a shorter text (a rewritten stream) resets the parse
// and rescans from the beginning.
func TestArgNameScanner_ShrinkResets(t *testing.T) {
	s := NewArgNameScanner(scanTool())
	if _, _, doomed := s.Feed(`{"command": "ls"}`); doomed {
		t.Fatal("valid args reported")
	}
	if key, _, doomed := s.Feed(`{"a":`); !doomed || key != "a" {
		t.Fatalf("expected rescan to report 'a', got key=%q doomed=%v", key, doomed)
	}
}
