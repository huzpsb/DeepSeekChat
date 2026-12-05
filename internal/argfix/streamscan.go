package argfix

import "hschat/internal/model"

// ArgNameScanner incrementally scans the JSON text of ONE tool call's
// streaming arguments and reports the first top-level argument key that
// neither the tool's InputSchema properties nor its ArgAliases declare.
//
// Why: while a tool call streams, its arguments arrive token by token.
// Once a top-level key is confirmed (its ':' arrived), the call is
// already doomed — validateArgs will reject it with "unknown argument"
// no matter what follows, and argfix cannot repair it either (the name
// is not a declared alias). The engine uses the report to terminate the
// LLM stream early and treat the call as ended at that key, saving the
// tokens of a generation that can never succeed.
//
// Tolerance mirrors validateArgs exactly: a tool whose schema declares
// no "properties" object cannot prove any name invalid (validateArgs
// skips its unknown-key check too), so the scanner never reports for
// it. Only top-level keys count: keys inside nested objects/arrays
// belong to the value's own schema, not to the tool. A root that is not
// an object (a model emitting a bare array or garbage) is likewise
// never reported — that failure is not provable at the key level.
type ArgNameScanner struct {
	valid map[string]bool // nil = cannot judge (no properties): never reports

	pos     int    // bytes of args consumed so far
	depth   int    // JSON nesting depth ({} and [] together)
	rootObj bool   // the root value is an object (only then can keys exist)
	inStr   bool   // inside a string literal
	esc     bool   // previous byte inside the string was '\'
	keyBuf  []byte // depth-1 root-object string literal currently being read
	keyEsc  bool   // that literal contains a JSON escape
	pending string // closed depth-1 literal awaiting ':' (key) or other (value)
	pendEsc bool   // that literal contained an escape
}

// NewArgNameScanner builds a scanner for the tool call arguments of one
// call to tool. nil tool / non-map schema / missing properties yield a
// scanner that never reports.
func NewArgNameScanner(tool *model.ToolDef) *ArgNameScanner {
	s := &ArgNameScanner{}
	if tool == nil {
		return s
	}
	schema, ok := tool.InputSchema.(map[string]any)
	if !ok {
		return s
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return s
	}
	valid := make(map[string]bool, len(props)+8)
	for name := range props {
		valid[name] = true
	}
	// aliases are repairable (RenameAliases renames them), so they count
	// as known names; a name known to no rule is what gets reported
	for _, aliases := range tool.ArgAliases {
		for _, alias := range aliases {
			valid[alias] = true
		}
	}
	s.valid = valid
	return s
}

// Feed consumes args — the tool call's accumulated arguments text — and
// returns (key, colonEnd, true) when a top-level key that no rule
// recognizes has been confirmed. args must be append-only between calls
// of the same scanner; only the new tail is consumed (the parse state
// persists across chunk boundaries, so keys, strings and escapes split
// across SSE chunks are handled). colonEnd is the index just past the
// key's ':' — the cut point for finalizing the doomed call:
// args[:colonEnd] + "null}" is well-formed JSON that keeps every
// earlier argument and the offending name, so the regular validation
// path can still tell the model exactly what was wrong.
//
// A key containing JSON escapes is never reported: schema-declared
// names are plain identifiers, so an escaped key cannot match one; the
// conservative choice only loses an early abort, never correctness.
func (s *ArgNameScanner) Feed(args string) (key string, colonEnd int, doomed bool) {
	// args never shrink for one tool call (parseSSE only appends); if a
	// caller hands us a rewritten, shorter text anyway, restart the parse
	if len(args) < s.pos {
		valid := s.valid
		*s = ArgNameScanner{valid: valid}
	}
	for s.pos < len(args) {
		c := args[s.pos]
		s.pos++
		if s.inStr {
			switch {
			case s.esc:
				s.esc = false
				if s.depth == 1 && s.rootObj {
					s.keyBuf = append(s.keyBuf, c)
					s.keyEsc = true
				}
			case c == '\\':
				s.esc = true
			case c == '"':
				s.inStr = false
				if s.depth == 1 && s.rootObj {
					s.pending, s.pendEsc = string(s.keyBuf), s.keyEsc
					s.keyBuf, s.keyEsc = nil, false
				}
			default:
				if s.depth == 1 && s.rootObj {
					s.keyBuf = append(s.keyBuf, c)
				}
			}
			continue
		}
		switch c {
		case '"':
			s.inStr = true
			s.keyBuf, s.keyEsc = nil, false
			s.pending = "" // a string cannot directly follow a closed one
		case '{', '[':
			if s.depth == 0 {
				s.rootObj = c == '{'
			}
			s.depth++
			s.pending = ""
		case '}', ']':
			s.depth--
			s.pending = ""
		case ':':
			// in well-formed JSON a ':' at depth 1 can only follow a key;
			// valid==nil means "cannot judge" (no properties), which must
			// never report
			if s.pending != "" && s.valid != nil && !s.valid[s.pending] && !s.pendEsc {
				return s.pending, s.pos, true
			}
			s.pending = ""
		case ',':
			s.pending = ""
		}
		// whitespace and primitive bytes (numbers, true/false/null, or
		// malformed junk) leave pending as-is: they cannot introduce a
		// key, and a ':' after them is malformed JSON, ignored above
	}
	return "", 0, false
}
