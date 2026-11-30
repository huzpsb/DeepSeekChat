package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hschat/internal/engine"
	"hschat/internal/llm"
	"hschat/internal/mcp"
	"hschat/internal/model"
	"hschat/internal/storage"
)

// setupGaslighterTest boots a minimal stack (engine + manager with a
// hand-written config, LLM client pointed at an unreachable endpoint) and
// wires the gaslighter as the engine's run-end hook — the same wiring
// newServer performs. The unreachable LLM makes every spawned loop run fail
// instantly, which is exactly the "dead key" second round the tests assert.
func setupGaslighterTest(t *testing.T) (*gaslighter, *engine.StreamEngine, *mcp.Manager) {
	t.Helper()
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	t.Cleanup(func() { os.Chdir(origDir) })

	mgr := mcp.NewManager()
	if err := mgr.UpdateConfig(func(cfg *model.MCPConfig) error {
		cfg.Gaslighting = model.GaslightingConfig{
			Enabled: true,
			Prompt:  "loop-prompt",
			Command: "echo dead",
		}
		return nil
	}); err != nil {
		t.Fatalf("config: %v", err)
	}
	// Disable before the chdir cleanup runs, so a hook that fires from a
	// lingering run goroutine at teardown stays inert.
	t.Cleanup(func() {
		_ = mgr.UpdateConfig(func(cfg *model.MCPConfig) error {
			cfg.Gaslighting.Enabled = false
			return nil
		})
	})

	e := engine.Init(llm.NewClient("http://127.0.0.1:1", "test-key", "mock"), nil)
	g := newGaslighter(e, mgr)
	// Safety first: with an empty gaslighting command the real default
	// would os.Exit the TEST binary. Tests that care install their own
	// recorder via stubSelfTerminate.
	g.selfTerminate = func() {}
	e.SetRunEndHook(g.onRunEnd)
	return g, e, mgr
}

// stubCommand replaces the real exec and records invocations on a channel
// (the run goroutine and the test communicate through it, no shared state).
func stubCommand(g *gaslighter) chan string {
	ch := make(chan string, 8)
	g.execCommand = func(ctx context.Context, name string, args ...string) error {
		ch <- strings.TrimSpace(name + " " + strings.Join(args, " "))
		return nil
	}
	return ch
}

// stubSelfTerminate replaces the process suicide with a channel recorder.
func stubSelfTerminate(g *gaslighter) chan string {
	ch := make(chan string, 1)
	g.selfTerminate = func() { ch <- "self_terminated" }
	return ch
}

func progressedChat(title string) *model.Chat {
	return &model.Chat{Title: title, Messages: []model.Message{
		{Role: "system", Content: "You are a helpful assistant.", SendToServer: true},
		{Role: "user", Content: "go", SendToServer: true},
		{Role: "assistant", Content: "done", SendToServer: true},
	}}
}

func initialOnlyChat(title string) *model.Chat {
	return &model.Chat{Title: title, Messages: []model.Message{
		{Role: "system", Content: "You are a helpful assistant.", SendToServer: true},
		{Role: "user", Content: "loop-prompt", SendToServer: true},
	}}
}

func waitGaslight(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("gaslight condition not met within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func chatTitles() map[string]bool {
	out := map[string]bool{}
	chats, _ := storage.ListChats()
	for _, c := range chats {
		out[c.Title] = true
	}
	return out
}

// ---- chatNeverProgressed ----

func TestChatNeverProgressed(t *testing.T) {
	cases := []struct {
		name    string
		msgs    []model.Message
		want    bool
		nilChat bool
	}{
		{"nil chat", nil, false, true},
		{"empty chat", []model.Message{}, false, false},
		{"system only", []model.Message{{Role: "system", Content: "s", SendToServer: true}}, true, false},
		{"system+user", []model.Message{
			{Role: "system", Content: "s", SendToServer: true},
			{Role: "user", Content: "u", SendToServer: true}}, true, false},
		{"user only", []model.Message{{Role: "user", Content: "u", SendToServer: true}}, true, false},
		{"with assistant", []model.Message{
			{Role: "system", Content: "s", SendToServer: true},
			{Role: "user", Content: "u", SendToServer: true},
			{Role: "assistant", Content: "a", SendToServer: true}}, false, false},
		{"with tool", []model.Message{
			{Role: "system", Content: "s", SendToServer: true},
			{Role: "user", Content: "u", SendToServer: true},
			{Role: "tool", ToolCallID: "c1", Name: "run", Content: "x", SendToServer: true}}, false, false},
		{"later user after assistant", []model.Message{
			{Role: "system", Content: "s", SendToServer: true},
			{Role: "user", Content: "first", SendToServer: true},
			{Role: "assistant", Content: "a", SendToServer: true},
			{Role: "user", Content: "second", SendToServer: true}}, false, false},
	}
	for _, tc := range cases {
		var chat *model.Chat
		if !tc.nilChat {
			chat = &model.Chat{Title: "x", Messages: tc.msgs}
		}
		if got := chatNeverProgressed(chat); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// ---- dead-key branch ----

// A chat whose last message is still the initial one (the disk view of a
// failed first request — empty wallet, dead endpoint) triggers the
// configured command, argv-split on whitespace, and spawns nothing.
func TestGaslighter_DeadKeyExecutesCommand(t *testing.T) {
	g, _, _ := setupGaslighterTest(t)
	ch := stubCommand(g)
	chat := initialOnlyChat("orig")
	storage.SaveChat(chat)

	g.onRunEnd(engine.RunEndInfo{Title: "orig", Chat: chat})

	select {
	case got := <-ch:
		if got != "echo dead" {
			t.Fatalf("command argv: got %q, want %q", got, "echo dead")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("dead-key command was not executed")
	}
	if titles := chatTitles(); len(titles) != 1 || !titles["orig"] {
		t.Fatalf("dead key must not spawn a loop chat, got %v", titles)
	}
}

// An empty (or whitespace-only) command selects process self-termination
// instead of running anything: /usr/bin/shutdown needs root and may simply
// fail, a Go process killing itself always works. Nothing is executed and
// no loop chat is spawned — the process is about to die anyway.
func TestGaslighter_DeadKeyEmptyCommandSelfTerminates(t *testing.T) {
	for _, command := range []string{"", "   "} {
		t.Run("command="+strconv.Quote(command), func(t *testing.T) {
			g, _, mgr := setupGaslighterTest(t)
			execCh := stubCommand(g)
			killCh := stubSelfTerminate(g)
			_ = mgr.UpdateConfig(func(cfg *model.MCPConfig) error {
				cfg.Gaslighting.Command = command
				return nil
			})
			chat := initialOnlyChat("orig")
			storage.SaveChat(chat)

			g.onRunEnd(engine.RunEndInfo{Title: "orig", Chat: chat})

			select {
			case <-killCh:
			case <-time.After(2 * time.Second):
				t.Fatalf("empty command must self-terminate the process")
			}
			select {
			case got := <-execCh:
				t.Fatalf("no command must be executed for an empty command, got %q", got)
			default:
			}
			if titles := chatTitles(); len(titles) != 1 {
				t.Fatalf("self-termination must not spawn a loop chat, got %v", titles)
			}
		})
	}
}

// ---- loop branch ----

// A progressed chat spawns a fresh loop chat: prompt as the run input
// (auto-continue on), root dir per config. The spawned run fails instantly
// (unreachable LLM), leaving ITS chat at the initial messages, so the next
// hook round takes the dead-key branch — the full two-round cycle, no
// further chats.
func TestGaslighter_LoopChatSpawnedAndCycled(t *testing.T) {
	g, _, _ := setupGaslighterTest(t)
	ch := stubCommand(g)
	chat := progressedChat("orig")
	storage.SaveChat(chat)

	g.onRunEnd(engine.RunEndInfo{Title: "orig", Chat: chat})

	// round 2: the spawned loop chat dies on the unreachable LLM
	select {
	case got := <-ch:
		if got != "echo dead" {
			t.Fatalf("round-2 command: got %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the spawned loop chat never reached the dead-key branch")
	}

	titles := chatTitles()
	if len(titles) != 2 || !titles["orig"] {
		t.Fatalf("exactly one loop chat must exist, got %v", titles)
	}
	var loop *model.Chat
	for title := range titles {
		if title != "orig" {
			loop, _ = storage.GetChat(title)
		}
	}
	if loop == nil {
		t.Fatalf("loop chat not found")
	}
	// system prompt from the config... (none configured) ...then the loop
	// prompt as the initial user message — nothing else: the failed
	// assistant placeholder was rolled back.
	if len(loop.Messages) != 1 || loop.Messages[0].Role != "user" || loop.Messages[0].Content != "loop-prompt" {
		t.Fatalf("loop chat must hold exactly the loop prompt, got %#v", loop.Messages)
	}
}

// Empty prompt falls back to the shipped default.
func TestGaslighter_LoopChatDefaultPrompt(t *testing.T) {
	g, _, mgr := setupGaslighterTest(t)
	ch := stubCommand(g)
	_ = mgr.UpdateConfig(func(cfg *model.MCPConfig) error {
		cfg.Gaslighting.Prompt = ""
		return nil
	})
	chat := progressedChat("orig")
	storage.SaveChat(chat)

	g.onRunEnd(engine.RunEndInfo{Title: "orig", Chat: chat})

	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("loop cycle did not complete")
	}
	for title := range chatTitles() {
		if title == "orig" {
			continue
		}
		loop, _ := storage.GetChat(title)
		if len(loop.Messages) != 1 || loop.Messages[0].Content != model.DefaultGaslightingPrompt {
			t.Fatalf("loop chat must use the default prompt, got %#v", loop.Messages)
		}
	}
}

// base_dir mapping: a non-default configured root dir lands in the loop
// chat's root_dir; the default root dir and unknown dirs both resolve to
// the storage convention "" (default).
func TestGaslighter_LoopChatBaseDir(t *testing.T) {
	cases := []struct {
		name     string
		baseDir  string
		rootDirs []string
		want     string
	}{
		{"non-default dir", "./proj", []string{"./agent", "./proj"}, "./proj"},
		{"default dir", "./agent", []string{"./agent", "./proj"}, ""},
		{"stale dir falls back", "./gone", []string{"./agent", "./proj"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, _, mgr := setupGaslighterTest(t)
			ch := stubCommand(g)
			_ = mgr.UpdateConfig(func(cfg *model.MCPConfig) error {
				cfg.Sandbox.RootDirs = tc.rootDirs
				cfg.Gaslighting.BaseDir = tc.baseDir
				return nil
			})
			chat := progressedChat("orig")
			storage.SaveChat(chat)

			g.onRunEnd(engine.RunEndInfo{Title: "orig", Chat: chat})

			select {
			case <-ch:
			case <-time.After(5 * time.Second):
				t.Fatalf("loop cycle did not complete")
			}
			for title := range chatTitles() {
				if title == "orig" {
					continue
				}
				loop, _ := storage.GetChat(title)
				if loop.RootDir != tc.want {
					t.Fatalf("loop chat root_dir: got %q, want %q", loop.RootDir, tc.want)
				}
			}
		})
	}
}

// The default system prompt is injected into loop chats like any
// user-created one.
func TestGaslighter_LoopChatSystemPrompt(t *testing.T) {
	g, _, mgr := setupGaslighterTest(t)
	ch := stubCommand(g)
	_ = mgr.UpdateConfig(func(cfg *model.MCPConfig) error {
		cfg.DefaultPrompt = "You are a helpful assistant."
		return nil
	})
	chat := progressedChat("orig")
	storage.SaveChat(chat)

	g.onRunEnd(engine.RunEndInfo{Title: "orig", Chat: chat})

	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("loop cycle did not complete")
	}
	for title := range chatTitles() {
		if title == "orig" {
			continue
		}
		loop, _ := storage.GetChat(title)
		if len(loop.Messages) != 2 || loop.Messages[0].Role != "system" || loop.Messages[0].Content != "You are a helpful assistant." {
			t.Fatalf("loop chat must carry the default system prompt, got %#v", loop.Messages)
		}
	}
}

// ---- guards ----

func TestGaslighter_DisabledDoesNothing(t *testing.T) {
	g, _, mgr := setupGaslighterTest(t)
	ch := stubCommand(g)
	_ = mgr.UpdateConfig(func(cfg *model.MCPConfig) error {
		cfg.Gaslighting.Enabled = false
		return nil
	})
	chat := progressedChat("orig")
	storage.SaveChat(chat)

	g.onRunEnd(engine.RunEndInfo{Title: "orig", Chat: chat})

	time.Sleep(300 * time.Millisecond)
	select {
	case got := <-ch:
		t.Fatalf("disabled gaslighting executed a command: %q", got)
	default:
	}
	if titles := chatTitles(); len(titles) != 1 {
		t.Fatalf("disabled gaslighting spawned chats: %v", titles)
	}
}

// Interrupted runs must never trigger anything — the stop button has to be
// a reliable way to end the loop.
func TestGaslighter_InterruptedDoesNothing(t *testing.T) {
	g, _, _ := setupGaslighterTest(t)
	ch := stubCommand(g)
	chat := progressedChat("orig")
	storage.SaveChat(chat)

	g.onRunEnd(engine.RunEndInfo{Title: "orig", Chat: chat, Interrupted: true})

	time.Sleep(300 * time.Millisecond)
	select {
	case got := <-ch:
		t.Fatalf("interrupted run executed a command: %q", got)
	default:
	}
	if titles := chatTitles(); len(titles) != 1 {
		t.Fatalf("interrupted run spawned chats: %v", titles)
	}
}

// While any other chat is still running, the just-finished one must stay
// quiet: only the last run standing triggers gaslighting.
func TestGaslighter_OtherChatsRunningSkips(t *testing.T) {
	g, e, _ := setupGaslighterTest(t)
	ch := stubCommand(g)

	// First request (the busy chat) is gated and then succeeds; every
	// later request fails — otherwise the loop chats would keep getting
	// replies and spawn chats forever within the test.
	var mu sync.Mutex
	served := false
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		first := !served
		served = true
		mu.Unlock()
		if !first {
			w.WriteHeader(http.StatusPaymentRequired)
			w.Write([]byte(`{"error":{"message":"Insufficient Balance"}}`))
			return
		}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"busy\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()
	e.SetClient(llm.NewClient(srv.URL, "test-key", "mock"))

	storage.SaveChat(&model.Chat{Title: "busy", Messages: []model.Message{
		{Role: "user", Content: "hold", SendToServer: true},
	}})
	if err := e.StartInference("busy", "", false); err != nil {
		t.Fatalf("start busy: %v", err)
	}
	waitGaslight(t, func() bool { return e.IsInferencingWith("busy") })

	chat := progressedChat("orig")
	storage.SaveChat(chat)
	g.onRunEnd(engine.RunEndInfo{Title: "orig", Chat: chat})

	time.Sleep(300 * time.Millisecond)
	select {
	case got := <-ch:
		t.Fatalf("command fired while another chat was running: %q", got)
	default:
	}
	if titles := chatTitles(); len(titles) != 2 {
		t.Fatalf("loop chat spawned while another chat was running: %v", titles)
	}

	close(gate)
	e.WaitForIdle("busy")
	// The busy chat got a reply, so the cycle continues with exactly one
	// loop chat; its own run then dies on the failing upstream (dead key)
	// and the loop ends there.
	waitGaslight(t, func() bool { return len(chatTitles()) == 3 })
	select {
	case got := <-ch:
		if got != "echo dead" {
			t.Fatalf("round-2 command: got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("the spawned loop chat never reached the dead-key branch")
	}
}

// ---- config API surface ----

// GET /api/config exposes the effective gaslighting settings (empty
// prompt/command resolved to the shipped defaults); PUT persists changes
// and rejects a base dir that is not a configured root dir.
func TestConfigAPI_Gaslighting(t *testing.T) {
	setupServerTest(t)
	srv := New(testStaticFS)

	get := func() map[string]any {
		req := httptest.NewRequest("GET", "/api/config", nil)
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET config: %d %s", w.Code, w.Body.String())
		}
		var out map[string]any
		if err := json.NewDecoder(w.Body).Decode(&out); err != nil {
			t.Fatalf("decode GET config: %v", err)
		}
		return out
	}
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("PUT", "/api/config", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)
		return w
	}

	// defaults: disabled, prompt materialized by the loader; an empty
	// command is the self-kill selector, not a missing value — the
	// loader must not backfill /usr/bin/shutdown into it.
	cfg := get()
	g, ok := cfg["gaslighting"].(map[string]any)
	if !ok {
		t.Fatalf("GET config must carry a gaslighting section, got %v", cfg)
	}
	if g["enabled"] != false {
		t.Errorf("gaslighting must default to disabled, got %v", g["enabled"])
	}
	if s, _ := g["prompt"].(string); s != model.DefaultGaslightingPrompt {
		t.Errorf("default prompt: got %q", s)
	}
	if c, _ := g["command"].(string); c != "" {
		t.Errorf("empty command must stay empty (self-kill), got %q", c)
	}

	// enable + customize (root dir added in the same request so base_dir
	// validates against the new list)
	w := put(`{"gaslighting_enabled": true, "gaslighting_prompt": "keep working", "gaslighting_command": "poweroff -f", "gaslighting_base_dir": "./proj", "root_dirs": ["./agent", "./proj"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT config: %d %s", w.Code, w.Body.String())
	}
	cfg = get()
	g = cfg["gaslighting"].(map[string]any)
	if g["enabled"] != true || g["prompt"] != "keep working" || g["command"] != "poweroff -f" || g["base_dir"] != "./proj" {
		t.Fatalf("updated gaslighting not echoed: %v", g)
	}

	// persisted, not just in-memory
	disk, err := storage.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !disk.Gaslighting.Enabled || disk.Gaslighting.BaseDir != "./proj" {
		t.Fatalf("gaslighting not persisted: %+v", disk.Gaslighting)
	}

	// unknown base dir -> 400
	w = put(`{"gaslighting_base_dir": "./nope"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unknown base dir must 400, got %d %s", w.Code, w.Body.String())
	}

	// empty prompt resets to the default; an empty command is stored
	// verbatim as the self-kill selector
	w = put(`{"gaslighting_prompt": "", "gaslighting_command": ""}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT reset: %d %s", w.Code, w.Body.String())
	}
	cfg = get()
	g = cfg["gaslighting"].(map[string]any)
	if g["prompt"] != model.DefaultGaslightingPrompt {
		t.Fatalf("empty prompt must reset to the default, got %v", g)
	}
	if c, _ := g["command"].(string); c != "" {
		t.Fatalf("empty command must stay empty (self-kill), got %q", c)
	}
}
