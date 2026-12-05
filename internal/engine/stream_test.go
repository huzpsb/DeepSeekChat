package engine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cont "hschat/internal/continue"
	"hschat/internal/llm"
	"hschat/internal/model"
	"hschat/internal/storage"
)

type mockExecutor struct{}

func (mockExecutor) IsToolApproved(string) (bool, bool) { return true, false }
func (mockExecutor) ToolExists(string) bool             { return true }
func (mockExecutor) ExecuteTool(context.Context, string, string) (*model.ToolResult, error) {
	return &model.ToolResult{Content: []model.ToolContent{{Type: "text", Text: "ok"}}}, nil
}
func (mockExecutor) GetAllowedTools() []model.ToolDef { return nil }
func (mockExecutor) GetToolDef(string) *model.ToolDef { return nil }

func setupEngineTest(t *testing.T) {
	t.Helper()
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	t.Cleanup(func() { os.Chdir(origDir) })
}

func newTestEngine(endpoint string) *StreamEngine {
	client := llm.NewClient(endpoint, "test-key", "mock")
	return Init(client, mockExecutor{})
}

func sseBody(deltas ...string) string {
	var b strings.Builder
	for _, d := range deltas {
		b.WriteString("data: {\"choices\":[{\"delta\":{\"content\":" + strconv.Quote(d) + "}}]}\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

func waitCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestSubscribe_IdleSession(t *testing.T) {
	setupEngineTest(t)
	e := newTestEngine("http://127.0.0.1:1")

	reader := e.Subscribe("nope")
	res, ok := reader.Wait(waitCtx(t))
	if !ok || !res.Reset {
		t.Fatalf("expected initial Reset, got %+v ok=%v", res, ok)
	}
	if res.Running {
		t.Fatalf("expected running=false for idle session")
	}
	res, ok = reader.Wait(waitCtx(t))
	if !ok || !res.Idle {
		t.Fatalf("expected Idle after Reset on idle session, got %+v ok=%v", res, ok)
	}
	// no more events: Wait should block until ctx expires
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, ok = reader.Wait(ctx)
	if ok {
		t.Fatalf("expected Wait to block on idle session")
	}
}

func TestRun_ReplayAndPersistence(t *testing.T) {
	setupEngineTest(t)
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-gate: // hold the LLM response until the test releases it
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(sseBody("he", "llo")))
	}))
	defer srv.Close()

	e := newTestEngine(srv.URL)
	chat := &model.Chat{Title: "c1", Messages: nil}
	if err := storage.SaveChat(chat); err != nil {
		t.Fatal(err)
	}

	if err := e.StartInference("c1", "hi", false); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := e.StartInference("c1", "again", false); err == nil {
		t.Fatalf("expected busy rejection for same chat")
	}

	reader := e.Subscribe("c1")
	res, ok := reader.Wait(waitCtx(t))
	if !ok || !res.Reset || !res.Running {
		t.Fatalf("expected Reset with running=true, got %+v ok=%v", res, ok)
	}

	close(gate)

	var got []cont.ContinueEvent
	sawIdle := false
	for !sawIdle {
		res, ok = reader.Wait(waitCtx(t))
		if !ok {
			t.Fatalf("subscription closed before idle")
		}
		got = append(got, res.Events...)
		if res.Idle {
			sawIdle = true
		}
	}
	e.WaitForIdle("c1")

	// whatever the replay start position was, the disk must now be authoritative
	saved, savedPos, running, err := e.ReadChatConsistent("c1")
	if err != nil {
		t.Fatal(err)
	}
	if running {
		t.Fatalf("expected not running")
	}
	if len(saved.Messages) != 2 || saved.Messages[0].Role != "user" || saved.Messages[1].Role != "assistant" {
		t.Fatalf("unexpected messages on disk: %#v", saved.Messages)
	}
	if saved.Messages[1].Content != "hello" {
		t.Fatalf("expected assistant content 'hello', got %q", saved.Messages[1].Content)
	}
	sess := e.getSession("c1", false)
	sess.mu.Lock()
	events := len(sess.events)
	sess.mu.Unlock()
	if savedPos != events {
		t.Fatalf("expected savedPos == len(events) after run end, got %d != %d", savedPos, events)
	}

	// a fresh subscriber after the run sees sync + idle, no stale events
	reader2 := e.Subscribe("c1")
	res, _ = reader2.Wait(waitCtx(t))
	if !res.Reset || res.Running {
		t.Fatalf("fresh subscriber expected idle Reset, got %+v", res)
	}
	res, _ = reader2.Wait(waitCtx(t))
	if !res.Idle {
		t.Fatalf("fresh subscriber expected Idle, got %+v", res)
	}
	_ = got
}

func TestRun_ParallelChats(t *testing.T) {
	setupEngineTest(t)
	var inFlight int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&inFlight, 1)
		defer atomic.AddInt32(&inFlight, -1)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(sseBody("x")))
	}))
	defer srv.Close()

	e := newTestEngine(srv.URL)
	storage.SaveChat(&model.Chat{Title: "a"})
	storage.SaveChat(&model.Chat{Title: "b"})

	if err := e.StartInference("a", "hi", false); err != nil {
		t.Fatalf("start a: %v", err)
	}
	if err := e.StartInference("b", "hi", false); err != nil {
		t.Fatalf("start b: %v (parallel chats must be allowed)", err)
	}
	if !e.IsInferencingWith("a") || !e.IsInferencingWith("b") {
		t.Fatalf("expected both chats inferencing")
	}
	close(release)
	e.WaitForIdle("a")
	e.WaitForIdle("b")

	savedA, _, _, _ := e.ReadChatConsistent("a")
	savedB, _, _, _ := e.ReadChatConsistent("b")
	if len(savedA.Messages) != 2 || len(savedB.Messages) != 2 {
		t.Fatalf("expected both chats to have 2 messages, got %d and %d", len(savedA.Messages), len(savedB.Messages))
	}
}

func TestRun_Interrupt(t *testing.T) {
	setupEngineTest(t)
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// hang until the test releases it or the client disconnects
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(hang)

	e := newTestEngine(srv.URL)
	storage.SaveChat(&model.Chat{Title: "c2"})

	if err := e.StartInference("c2", "hi", false); err != nil {
		t.Fatalf("start: %v", err)
	}
	// give the goroutine a moment to reach the HTTP call
	time.Sleep(100 * time.Millisecond)
	if accepted := e.RequestInterrupt("c2"); !accepted {
		t.Fatalf("expected interrupt request to be accepted while running")
	}

	done := make(chan struct{})
	go func() {
		e.WaitForIdle("c2")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("interrupt did not stop the run")
	}

	saved, savedPos, running, _ := e.ReadChatConsistent("c2")
	if running {
		t.Fatalf("expected not running after interrupt")
	}
	if len(saved.Messages) == 0 {
		t.Fatalf("expected at least the user message on disk after interrupt")
	}
	sess := e.getSession("c2", false)
	sess.mu.Lock()
	events := len(sess.events)
	sess.mu.Unlock()
	if savedPos != events {
		t.Fatalf("savedPos mismatch after interrupt: %d != %d", savedPos, events)
	}
}

func TestRequestInterrupt_NoSession(t *testing.T) {
	setupEngineTest(t)
	e := newTestEngine("http://127.0.0.1:1")

	if accepted := e.RequestInterrupt("missing"); accepted {
		t.Fatalf("expected interrupt request for missing session to be rejected")
	}
}

func TestEventReader_GenReset(t *testing.T) {
	setupEngineTest(t)
	e := newTestEngine("http://127.0.0.1:1")
	sess := e.getSession("g", true)

	sess.mu.Lock()
	sess.running = true
	sess.gen = 1
	sess.events = []cont.ContinueEvent{{Type: "user_added", Content: "a"}}
	sess.savedPos = 1
	sess.broadcastLocked()
	sess.mu.Unlock()

	reader := e.Subscribe("g")
	res, ok := reader.Wait(waitCtx(t))
	if !ok || !res.Reset || res.Gen != 1 || res.SavedPos != 1 {
		t.Fatalf("unexpected initial reset: %+v", res)
	}

	// simulate a new run: gen bump + cleared log
	sess.mu.Lock()
	sess.gen = 2
	sess.events = nil
	sess.savedPos = 0
	sess.broadcastLocked()
	sess.mu.Unlock()

	res, ok = reader.Wait(waitCtx(t))
	if !ok || !res.Reset || res.Gen != 2 || res.SavedPos != 0 {
		t.Fatalf("expected Reset for new gen, got %+v", res)
	}

	// new events of gen 2 are delivered
	sess.mu.Lock()
	sess.events = append(sess.events, cont.ContinueEvent{Type: "delta", Content: "x"})
	sess.broadcastLocked()
	sess.mu.Unlock()

	res, ok = reader.Wait(waitCtx(t))
	if !ok || len(res.Events) != 1 || res.Events[0].Type != "delta" {
		t.Fatalf("expected live delta, got %+v", res)
	}

	// run finishes -> idle exactly once
	sess.mu.Lock()
	sess.running = false
	sess.broadcastLocked()
	sess.mu.Unlock()

	res, ok = reader.Wait(waitCtx(t))
	if !ok || !res.Idle {
		t.Fatalf("expected Idle, got %+v", res)
	}

	// and a third run resets again with running=true
	sess.mu.Lock()
	sess.gen = 3
	sess.events = nil
	sess.savedPos = 0
	sess.running = true
	sess.broadcastLocked()
	sess.mu.Unlock()

	res, ok = reader.Wait(waitCtx(t))
	if !ok || !res.Reset || res.Gen != 3 || !res.Running {
		t.Fatalf("expected Reset running=true for gen 3, got %+v", res)
	}
}

func TestRun_ReconnectAfterMidRunSave(t *testing.T) {
	setupEngineTest(t)
	var reqCount int32
	gate2 := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&reqCount, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			// first request: a tool call, then done
			w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"some_tool\",\"arguments\":\"{}\"}}]}}]}\n\ndata: [DONE]\n\n"))
			return
		}
		// second request: gated, then the final answer
		select {
		case <-gate2:
		case <-r.Context().Done():
			return
		}
		w.Write([]byte(sseBody("final")))
	}))
	defer srv.Close()

	e := newTestEngine(srv.URL)
	storage.SaveChat(&model.Chat{Title: "tc"})

	if err := e.StartInference("tc", "hi", true); err != nil {
		t.Fatalf("start: %v", err)
	}

	// wait until the tool result is persisted (mid-run save happened)
	deadline := time.Now().Add(5 * time.Second)
	var savedPosAtConnect int
	for {
		chat, savedPos, _, _ := e.ReadChatConsistent("tc")
		if len(chat.Messages) >= 3 && chat.Messages[2].Role == "tool" {
			savedPosAtConnect = savedPos
			break
		}
		if time.Now().After(deadline) {
			chat2, _, _, _ := e.ReadChatConsistent("tc")
			t.Fatalf("tool result not persisted; messages=%#v", chat2.Messages)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// reconnect now: replay must start exactly at the persisted position,
	// so user_added / tool_call / tool_result are NOT replayed
	reader := e.Subscribe("tc")
	res, ok := reader.Wait(waitCtx(t))
	if !ok || !res.Reset {
		t.Fatalf("expected Reset, got %+v", res)
	}
	if res.SavedPos != savedPosAtConnect {
		t.Fatalf("replay start %d != persisted %d", res.SavedPos, savedPosAtConnect)
	}

	close(gate2)

	var replayed []string
	for {
		res, ok = reader.Wait(waitCtx(t))
		if !ok {
			t.Fatalf("subscription closed early")
		}
		for _, ev := range res.Events {
			replayed = append(replayed, ev.Type)
		}
		if res.Idle {
			break
		}
	}
	for _, typ := range replayed {
		if typ == "user_added" || typ == "tool_call" || typ == "tool_result" {
			t.Fatalf("persisted event %q was replayed (would render twice)", typ)
		}
	}

	saved, savedPos, running, _ := e.ReadChatConsistent("tc")
	if running {
		t.Fatalf("expected not running")
	}
	if len(saved.Messages) != 4 || saved.Messages[3].Content != "final" {
		t.Fatalf("unexpected final messages: %#v", saved.Messages)
	}
	sess := e.getSession("tc", false)
	sess.mu.Lock()
	events := len(sess.events)
	sess.mu.Unlock()
	if savedPos != events {
		t.Fatalf("final savedPos %d != events %d", savedPos, events)
	}
}

func TestReadChatConsistent_NoSession(t *testing.T) {
	setupEngineTest(t)
	e := newTestEngine("http://127.0.0.1:1")
	_, _, _, err := e.ReadChatConsistent("missing")
	if err == nil {
		t.Fatalf("expected error for missing chat")
	}
}

func TestStatusChangeNotifications(t *testing.T) {
	setupEngineTest(t)
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(sseBody("hi")))
	}))
	defer srv.Close()

	e := newTestEngine(srv.URL)
	storage.SaveChat(&model.Chat{Title: "s1"})

	running, v0 := e.RunningChatsSnapshot()
	if len(running) != 0 {
		t.Fatalf("expected empty initial running set, got %v", running)
	}

	if err := e.StartInference("s1", "hi", false); err != nil {
		t.Fatalf("start: %v", err)
	}
	running, v1, ok := e.WaitStatusChange(waitCtx(t), v0)
	if !ok || !running["s1"] {
		t.Fatalf("expected running={s1:true} after start, got %v ok=%v", running, ok)
	}

	// no transition while the run is gated: Wait must block until ctx expiry
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, _, ok := e.WaitStatusChange(ctx, v1); ok {
		t.Fatalf("expected WaitStatusChange to block while the running set is unchanged")
	}

	close(gate)
	running, _, ok = e.WaitStatusChange(waitCtx(t), v1)
	if !ok || len(running) != 0 {
		t.Fatalf("expected empty running set after run end, got %v ok=%v", running, ok)
	}
	e.WaitForIdle("s1")
}

// Regression: a run that fails instantly (last message malformed) emits its
// error event and finishes before any subscriber processes the gen reset.
// The error event is never persisted, yet savedPos covers it, so without
// re-delivery on Reset the failure reason would be lost forever.
func TestRun_InstantErrorRedeliveredOnReset(t *testing.T) {
	setupEngineTest(t)
	// no LLM call happens: the orphan tool message fails validation first
	e := newTestEngine("http://127.0.0.1:1")
	storage.SaveChat(&model.Chat{
		Title: "bad",
		Messages: []model.Message{
			{Role: "tool", ToolCallID: "call_orphan", Name: "some_tool", Content: "x", SendToServer: true},
		},
	})

	if err := e.StartInference("bad", "", false); err != nil {
		t.Fatalf("start: %v", err)
	}
	e.WaitForIdle("bad")

	// savedPos already covers the (unpersisted) error event: a plain replay
	// from savedPos would never deliver it
	sess := e.getSession("bad", false)
	sess.mu.Lock()
	events := len(sess.events)
	savedPos := sess.savedPos
	sess.mu.Unlock()
	if events == 0 || savedPos != events {
		t.Fatalf("expected savedPos to cover the error event, got savedPos=%d events=%d", savedPos, events)
	}

	// a subscriber that only now processes the reset must still see the error
	reader := e.Subscribe("bad")
	res, ok := reader.Wait(waitCtx(t))
	if !ok || !res.Reset {
		t.Fatalf("expected Reset, got %+v ok=%v", res, ok)
	}
	if len(res.Errors) != 1 || res.Errors[0].Type != "error" || res.Errors[0].Error == nil {
		t.Fatalf("expected the run error to be re-delivered on Reset, got %+v", res)
	}
	if res.Errors[0].Error.Type != "orphan_tool" {
		t.Fatalf("unexpected error type %q", res.Errors[0].Error.Type)
	}

	res, ok = reader.Wait(waitCtx(t))
	if !ok || !res.Idle {
		t.Fatalf("expected Idle after Reset, got %+v ok=%v", res, ok)
	}
}

// Regression: an upstream failure of the LLM request must stay an out-of-band
// error event. The error text is neither written into the chat nor part of
// the next request: the run that follows a failed one sends exactly the
// messages that were on disk before the failure (the error div a tab shows
// for it is transient, see web/js/continue.js). The sync payload keeps
// re-delivering the failure to a subscriber that attaches while the session
// is idle — that is the only place it lives.
func TestRun_UpstreamErrorIsNotPersistedOrResent(t *testing.T) {
	setupEngineTest(t)

	var mu sync.Mutex
	var bodies []string
	fail := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(data))
		f := fail
		mu.Unlock()
		if f {
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, `{"error":{"message":"http2: timeout awaiting response headers"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sseBody("recovered"))
	}))
	defer srv.Close()

	e := newTestEngine(srv.URL)
	title := "flaky"
	before := []model.Message{
		{Role: "system", Content: "You are a helpful assistant.", SendToServer: true},
		{Role: "user", Content: "hello", SendToServer: true},
	}
	if err := storage.SaveChat(&model.Chat{Title: title, Messages: before}); err != nil {
		t.Fatal(err)
	}

	if err := e.StartInference(title, "", true); err != nil {
		t.Fatalf("start: %v", err)
	}
	e.WaitForIdle(title)

	// the failure reached the subscribers...
	reader := e.Subscribe(title)
	res, ok := reader.Wait(waitCtx(t))
	if !ok || !res.Reset || len(res.Errors) != 1 || res.Errors[0].Error == nil {
		t.Fatalf("expected the upstream failure on the idle sync, got %+v ok=%v", res, ok)
	}
	if detail := res.Errors[0].Error.Detail; !strings.Contains(detail, "timeout awaiting response headers") {
		t.Fatalf("unexpected error detail %q", detail)
	}
	// ...and nothing else: the file is what it was before the run
	saved, _, _, err := e.ReadChatConsistent(title)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(saved.Messages, before) {
		t.Fatalf("failed run must not touch the chat, got %#v", saved.Messages)
	}

	// the retry sends the pre-failure messages, never the error text
	mu.Lock()
	fail = false
	mu.Unlock()
	if err := e.StartInference(title, "", true); err != nil {
		t.Fatalf("retry: %v", err)
	}
	e.WaitForIdle(title)

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(bodies))
	}
	for i, body := range bodies {
		if strings.Contains(body, "timeout awaiting response headers") || strings.Contains(body, "502") {
			t.Fatalf("request %d leaks the upstream error: %s", i, body)
		}
	}
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(bodies[1]), &req); err != nil {
		t.Fatalf("retry request body: %v", err)
	}
	if len(req.Messages) != len(before) {
		t.Fatalf("retry sent %d messages, want the %d from before the failure", len(req.Messages), len(before))
	}
	for i, m := range req.Messages {
		if m.Role != before[i].Role || m.Content != before[i].Content {
			t.Fatalf("retry message %d = %s %q, want %s %q", i, m.Role, m.Content, before[i].Role, before[i].Content)
		}
	}
}

// existsExecutor overrides ToolExists so specific tool names (or all of
// them) can be made invalid, exercising the findInvalidToolCalls path.
type existsExecutor struct {
	mockExecutor
	exists func(string) bool
}

func (x existsExecutor) ToolExists(name string) bool { return x.exists(name) }

// TestRun_InvalidToolCall_ReadonlyContinues pins the read-mode parity
// with the CLI runner: a malformed tool call must NOT emit
// error{invalid_tool_calls} and stall the run — readonly offers no
// message editing to repair it by hand, so the invalid call is answered
// with a "tool not found" tool_result and streaming continues. writable
// keeps the default stop-and-report behavior (the user can fix the
// message there).
func TestRun_InvalidToolCall_ReadonlyContinues(t *testing.T) {
	for _, tc := range []struct {
		mode       string
		wantError  bool
		wantResult bool
	}{
		{"readonly", false, true},
		{"writable", true, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			setupEngineTest(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Write([]byte(sseBody("after")))
			}))
			defer srv.Close()

			client := llm.NewClient(srv.URL, "test-key", "mock")
			e := Init(client, existsExecutor{exists: func(string) bool { return false }})
			e.SetMode(tc.mode)

			title := "invalid-" + tc.mode
			chat := &model.Chat{Title: title, Messages: []model.Message{{
				Role:         "assistant",
				SendToServer: true,
				ToolCalls: []model.ToolCall{{
					ID:       "bad1",
					Function: model.FunctionCall{Name: "no_such_tool", Arguments: "{}"},
				}},
			}}}
			if err := storage.SaveChat(chat); err != nil {
				t.Fatal(err)
			}

			if err := e.StartInference(title, "", false); err != nil {
				t.Fatalf("start: %v", err)
			}

			reader := e.Subscribe(title)
			var sawIdle, gotErr, gotResult bool
			var resultContent string
			for !sawIdle {
				res, ok := reader.Wait(waitCtx(t))
				if !ok {
					t.Fatalf("subscription closed before idle")
				}
				if len(res.Errors) > 0 {
					gotErr = true
				}
				for _, evt := range res.Events {
					switch {
					case evt.Type == "error":
						gotErr = true
					case evt.Type == "tool_result" && evt.ToolResult != nil:
						gotResult = true
						resultContent = evt.ToolResult.Message.Content
					}
				}
				if res.Idle {
					sawIdle = true
				}
			}
			e.WaitForIdle(title)

			if gotErr != tc.wantError {
				t.Errorf("error event: got %v, want %v", gotErr, tc.wantError)
			}
			if gotResult != tc.wantResult {
				t.Errorf("tool_result event: got %v (content=%q), want %v", gotResult, resultContent, tc.wantResult)
			}
			if tc.wantResult && resultContent != "tool not found" {
				t.Errorf("expected 'tool not found' result, got %q", resultContent)
			}

			// readonly must have driven the loop to a follow-up assistant
			// answer; writable must have left the chat untouched.
			saved, _, _, err := e.ReadChatConsistent(title)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantResult {
				if len(saved.Messages) != 3 || saved.Messages[1].Role != "tool" || saved.Messages[2].Content != "after" {
					t.Fatalf("unexpected readonly messages: %#v", saved.Messages)
				}
			} else if len(saved.Messages) != 1 {
				t.Fatalf("writable must not append anything, got %#v", saved.Messages)
			}
		})
	}
}

// toolDefExecutor answers GetToolDef from a fixed table so the engine's
// early-doom arg-name detection has a schema to check against.
type toolDefExecutor struct {
	mockExecutor
	defs map[string]*model.ToolDef
}

func (x toolDefExecutor) GetToolDef(name string) *model.ToolDef { return x.defs[name] }

// TestRun_DoomedArgAbortsStreamEarly pins the early-doom detection: once
// a streaming tool call confirms a top-level argument name that neither
// the schema nor argfix knows ({"command1": for a tool whose properties
// are command/files), the LLM stream is cut short but treated as a NORMAL
// completion. The mock server hangs after the bad key and must observe
// the hang-up (the tail is never consumed); the run emits no error event;
// the stored call is finalized at the offending key; and readonly answers
// the doomed call with an error tool_result, driving the model's
// self-correction in a second request.
func TestRun_DoomedArgAbortsStreamEarly(t *testing.T) {
	setupEngineTest(t)

	runDef := &model.ToolDef{
		Name:        "run",
		Description: "run a command",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{"type": "string"},
			},
			"required": []any{"command"},
		},
	}

	nameFrame := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"run"}}]}}]}` + "\n\n"
	doomedFrame := func(args string) string {
		return `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":` + strconv.Quote(args) + `}}]}}]}` + "\n\n"
	}

	var requests int32
	hungUp := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if atomic.AddInt32(&requests, 1) == 1 {
			// name first (parseSSE only emits tool_call once the name is
			// known), then a valid prefix and the doomed key; the rest of
			// the value ("if (" and everything after) must never be streamed
			w.Write([]byte(nameFrame))
			w.Write([]byte(doomedFrame(`{"command": "ls", "command1":`)))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				close(hungUp)
			case <-time.After(10 * time.Second):
			}
			return
		}
		w.Write([]byte(sseBody("fixed")))
	}))
	defer srv.Close()

	client := llm.NewClient(srv.URL, "test-key", "mock")
	e := Init(client, toolDefExecutor{defs: map[string]*model.ToolDef{"run": runDef}})
	e.SetMode("readonly")

	title := "doomed"
	chat := &model.Chat{Title: title, Messages: []model.Message{
		{Role: "user", Content: "run something", SendToServer: true},
	}}
	if err := storage.SaveChat(chat); err != nil {
		t.Fatal(err)
	}

	if err := e.StartInference(title, "", true); err != nil {
		t.Fatalf("start: %v", err)
	}

	reader := e.Subscribe(title)
	var sawIdle, gotErr bool
	var toolCallArgs, resultContent string
	for !sawIdle {
		res, ok := reader.Wait(waitCtx(t))
		if !ok {
			t.Fatalf("subscription closed before idle")
		}
		if len(res.Errors) > 0 {
			gotErr = true
		}
		for _, evt := range res.Events {
			switch {
			case evt.Type == "error":
				gotErr = true
			case evt.Type == "tool_call" && evt.ToolCall != nil:
				toolCallArgs = evt.ToolCall.Function.Arguments
			case evt.Type == "tool_result" && evt.ToolResult != nil:
				resultContent = evt.ToolResult.Message.Content
			}
		}
		if res.Idle {
			sawIdle = true
		}
	}
	e.WaitForIdle(title)

	if gotErr {
		t.Fatal("the aborted stream must be a normal termination: no error event")
	}
	if want := `{"command": "ls", "command1":null}`; toolCallArgs != want {
		t.Errorf("finalized args: got %q, want %q", toolCallArgs, want)
	}
	if !strings.HasPrefix(resultContent, "Error:") {
		t.Errorf("expected error tool_result for the doomed call, got %q", resultContent)
	}
	if !strings.Contains(resultContent, "command1") {
		t.Errorf("the tool_result must name the offending argument, got %q", resultContent)
	}
	select {
	case <-hungUp:
	case <-time.After(5 * time.Second):
		t.Fatal("engine did not hang up on the doomed stream")
	}
	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Errorf("expected the self-correction follow-up request, got %d requests", got)
	}

	saved, _, _, err := e.ReadChatConsistent(title)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Messages) != 4 {
		t.Fatalf("expected [user, assistant(tool_call), tool(error), assistant], got %#v", saved.Messages)
	}
	if saved.Messages[1].ToolCalls[0].Function.Arguments != `{"command": "ls", "command1":null}` {
		t.Errorf("persisted args: %q", saved.Messages[1].ToolCalls[0].Function.Arguments)
	}
	if !strings.HasPrefix(saved.Messages[2].Content, "Error:") {
		t.Errorf("persisted tool result: %q", saved.Messages[2].Content)
	}
	if saved.Messages[3].Content != "fixed" {
		t.Errorf("expected the corrected answer 'fixed', got %q", saved.Messages[3].Content)
	}
}
