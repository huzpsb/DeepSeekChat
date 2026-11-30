package engine

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hschat/internal/model"
	"hschat/internal/storage"
)

// A completed run must hand the hook the post-save chat (== disk state)
// and Interrupted=false.
func TestRunEndHook_CompletedRun(t *testing.T) {
	setupEngineTest(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(sseBody("hello")))
	}))
	defer srv.Close()

	e := newTestEngine(srv.URL)
	hookCh := make(chan RunEndInfo, 4)
	e.SetRunEndHook(func(info RunEndInfo) { hookCh <- info })
	storage.SaveChat(&model.Chat{Title: "hook-done"})

	if err := e.StartInference("hook-done", "hi", false); err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case info := <-hookCh:
		if info.Title != "hook-done" {
			t.Errorf("title: got %q", info.Title)
		}
		if info.Interrupted {
			t.Errorf("a completed run must not report Interrupted")
		}
		if len(info.Chat.Messages) != 2 || info.Chat.Messages[1].Content != "hello" {
			t.Errorf("hook chat must mirror the post-save disk state, got %#v", info.Chat.Messages)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("hook was not invoked after the run finished")
	}
	e.WaitForIdle("hook-done")
}

// A failed run (upstream 500): the assistant placeholder is rolled back, so
// the hook's chat ends with the initial messages — the disk-side signature
// gaslighting reads as "the key is dead".
func TestRunEndHook_FailedRunSeesInitialMessages(t *testing.T) {
	setupEngineTest(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
		w.Write([]byte(`{"error":{"message":"Insufficient Balance"}}`))
	}))
	defer srv.Close()

	e := newTestEngine(srv.URL)
	hookCh := make(chan RunEndInfo, 4)
	e.SetRunEndHook(func(info RunEndInfo) { hookCh <- info })
	before := []model.Message{
		{Role: "system", Content: "You are a helpful assistant.", SendToServer: true},
	}
	storage.SaveChat(&model.Chat{Title: "hook-fail", Messages: before})

	if err := e.StartInference("hook-fail", "go", false); err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case info := <-hookCh:
		if len(info.Chat.Messages) != 2 || info.Chat.Messages[1].Role != "user" {
			t.Fatalf("failed run must leave the chat at its initial messages, got %#v", info.Chat.Messages)
		}
		if info.Interrupted {
			t.Errorf("an upstream failure is not an interrupt")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("hook was not invoked after the failed run")
	}
	e.WaitForIdle("hook-fail")
}

// An interrupted run reports Interrupted=true: someone is at the keyboard,
// unattended automation must not react to it.
func TestRunEndHook_InterruptedRun(t *testing.T) {
	setupEngineTest(t)
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(hang)

	e := newTestEngine(srv.URL)
	hookCh := make(chan RunEndInfo, 4)
	e.SetRunEndHook(func(info RunEndInfo) { hookCh <- info })
	storage.SaveChat(&model.Chat{Title: "hook-int"})

	if err := e.StartInference("hook-int", "hi", false); err != nil {
		t.Fatalf("start: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if accepted := e.RequestInterrupt("hook-int"); !accepted {
		t.Fatalf("interrupt not accepted")
	}
	select {
	case info := <-hookCh:
		if !info.Interrupted {
			t.Errorf("an interrupted run must report Interrupted=true")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("hook was not invoked after the interrupt")
	}
	e.WaitForIdle("hook-int")
}

// No hook registered: business as usual (the default before the server
// wires the gaslighter).
func TestRunEndHook_NilHookIsFine(t *testing.T) {
	setupEngineTest(t)
	e := newTestEngine("http://127.0.0.1:1")
	storage.SaveChat(&model.Chat{Title: "no-hook"})
	if err := e.StartInference("no-hook", "hi", false); err != nil {
		t.Fatalf("start: %v", err)
	}
	e.WaitForIdle("no-hook")
}
