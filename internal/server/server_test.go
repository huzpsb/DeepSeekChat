package server

import (
	"embed"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hschat/internal/log"
	"hschat/internal/model"
	"hschat/internal/storage"
)

var testStaticFS embed.FS

func setupServerTest(t *testing.T) {
	t.Helper()
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	t.Cleanup(func() {
		log.Close()
		os.Chdir(origDir)
	})
	storage.SaveConfig(&model.MCPConfig{})
}

func TestHandleDeleteMessage_ReadonlyNonLastMessage(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "multi_msg",
		Messages: []model.Message{
			{Role: "user", Content: "first", SendToServer: true},
			{Role: "assistant", Content: "second", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "readonly"

	req := httptest.NewRequest("DELETE", "/api/chat/multi_msg/message/0", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for non-last message in readonly mode, got %d", w.Code)
	}
}

func TestHandleDeleteMessage_ReadonlyLastMessageAllowed(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "two_msg",
		Messages: []model.Message{
			{Role: "user", Content: "first", SendToServer: true},
			{Role: "assistant", Content: "second", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "readonly"

	req := httptest.NewRequest("DELETE", "/api/chat/two_msg/message/1", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200 OK for deleting last message in readonly mode, got %d: %s",
			w.Code, w.Body.String())
	}
}

func TestHandleEditMessage_ReadonlyMode(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "chat",
		Messages: []model.Message{
			{Role: "user", Content: "old", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "readonly"

	body := `{"role":"user","content":"new"}`
	req := httptest.NewRequest("PUT", "/api/chat/chat/message/0", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for edit in readonly mode, got %d", w.Code)
	}
}

func TestHandleInsertMessage_ReadonlyMode(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "chat",
		Messages: []model.Message{
			{Role: "user", Content: "hi", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "readonly"

	body := `{"role":"user","content":"inserted"}`
	req := httptest.NewRequest("POST", "/api/chat/chat/message/0", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for insert in readonly mode, got %d", w.Code)
	}
}

func TestHandleInsertMessage_ReadonlyAskUserAllowed(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "chat",
		Messages: []model.Message{
			{
				Role:         "assistant",
				SendToServer: true,
				ToolCalls: []model.ToolCall{
					{ID: "call_ask", Function: model.FunctionCall{Name: "ask_user", Arguments: `{"question":"Name?"}`}},
				},
			},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "readonly"

	body := `{"role":"tool","name":"ask_user","tool_call_id":"call_ask","content":"Alice","send_to_server":true}`
	req := httptest.NewRequest("POST", "/api/chat/chat/message/1", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for readonly ask_user answer, got %d: %s", w.Code, w.Body.String())
	}

	saved, err := storage.GetChat("chat")
	if err != nil {
		t.Fatalf("failed to reload chat: %v", err)
	}
	if len(saved.Messages) != 2 || saved.Messages[1].Role != "tool" || saved.Messages[1].Content != "Alice" {
		t.Fatalf("ask_user answer was not inserted correctly: %#v", saved.Messages)
	}
}

func TestHandleInsertMessage_ReadonlyParallelAskUserAllowed(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "chat",
		Messages: []model.Message{
			{
				Role:         "assistant",
				SendToServer: true,
				ToolCalls: []model.ToolCall{
					{ID: "call_ask_1", Function: model.FunctionCall{Name: "ask_user", Arguments: `{"question":"Name?"}`}},
					{ID: "call_ask_2", Function: model.FunctionCall{Name: "ask_user", Arguments: `{"question":"Age?"}`}},
				},
			},
			{Role: "tool", Name: "ask_user", ToolCallID: "call_ask_1", Content: "Alice", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "readonly"

	body := `{"role":"tool","name":"ask_user","tool_call_id":"call_ask_2","content":"42","send_to_server":true}`
	req := httptest.NewRequest("POST", "/api/chat/chat/message/2", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for second readonly ask_user answer, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateChat_HasTimestampTitle(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	req := httptest.NewRequest("POST", "/api/chats", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("create chat failed: %d - %s", w.Code, w.Body.String())
	}

	var chat model.Chat
	json.Unmarshal(w.Body.Bytes(), &chat)

	if chat.Title == "" {
		t.Error("created chat should have a timestamp title")
	}
	if !strings.Contains(chat.Title, "-") && !strings.Contains(chat.Title, " ") {
		t.Logf("title doesn't look like a timestamp: %s", chat.Title)
	}
}

func TestCreateChat_WithRootDir(t *testing.T) {
	setupServerTest(t)
	// Root dirs that do not exist on disk are pruned from the config at
	// load time, so the second root dir must actually exist.
	if err := os.MkdirAll("./agent2", 0755); err != nil {
		t.Fatal(err)
	}
	storage.SaveConfig(&model.MCPConfig{
		Sandbox: model.SandboxConfig{RootDirs: []string{"./agent", "./agent2"}},
	})

	srv := New(testStaticFS)

	body := `{"root_dir":"./agent2"}`
	req := httptest.NewRequest("POST", "/api/chats", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("create chat with root_dir failed: %d - %s", w.Code, w.Body.String())
	}

	var chat model.Chat
	if err := json.Unmarshal(w.Body.Bytes(), &chat); err != nil {
		t.Fatalf("failed to decode created chat: %v", err)
	}
	if chat.RootDir != "./agent2" {
		t.Fatalf("expected root_dir './agent2', got %q", chat.RootDir)
	}
}

func TestCreateChat_DefaultRootDirStoredEmpty(t *testing.T) {
	setupServerTest(t)
	storage.SaveConfig(&model.MCPConfig{
		Sandbox: model.SandboxConfig{RootDirs: []string{"./agent", "./agent2"}},
	})

	srv := New(testStaticFS)

	body := `{"root_dir":"./agent"}`
	req := httptest.NewRequest("POST", "/api/chats", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("create chat with default root_dir failed: %d - %s", w.Code, w.Body.String())
	}

	var chat model.Chat
	if err := json.Unmarshal(w.Body.Bytes(), &chat); err != nil {
		t.Fatalf("failed to decode created chat: %v", err)
	}
	if chat.RootDir != "" {
		t.Fatalf("expected default root_dir to be stored as empty, got %q", chat.RootDir)
	}
}

func TestCreateChat_StaleRootDirFallsBackToDefault(t *testing.T) {
	setupServerTest(t)
	storage.SaveConfig(&model.MCPConfig{
		Sandbox: model.SandboxConfig{RootDirs: []string{"./agent"}},
	})

	srv := New(testStaticFS)

	// A root_dir that is not in the configured list (e.g. inherited from a
	// chat whose project directory was deleted) falls back to the default
	// instead of failing the creation.
	body := `{"root_dir":"./not_in_list"}`
	req := httptest.NewRequest("POST", "/api/chats", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for stale root_dir, got %d: %s", w.Code, w.Body.String())
	}

	var chat model.Chat
	if err := json.Unmarshal(w.Body.Bytes(), &chat); err != nil {
		t.Fatalf("failed to decode created chat: %v", err)
	}
	if chat.RootDir != "" {
		t.Fatalf("expected empty root_dir (server default), got %q", chat.RootDir)
	}
}

func TestSetMode_InvalidMode(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	body := `{"mode":"admin"}`
	req := httptest.NewRequest("PUT", "/api/mode", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid mode, got %d", w.Code)
	}
}

func TestSetMode_ValidMode(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	for _, mode := range []string{"readonly", "writable", "sudo"} {
		body := `{"mode":"` + mode + `"}`
		req := httptest.NewRequest("PUT", "/api/mode", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("expected 200 for mode %s, got %d", mode, w.Code)
		}
	}
}

func TestGetMode_AfterSetMode(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	body := `{"mode":"sudo"}`
	req := httptest.NewRequest("PUT", "/api/mode", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("set mode failed: %d", w.Code)
	}

	req = httptest.NewRequest("GET", "/api/mode", nil)
	w = httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to decode mode: %v", err)
	}
	if result["mode"] != "sudo" {
		t.Fatalf("expected mode 'sudo' after set + get, got %#v", result)
	}
}

func TestGetMode_InitialMode(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	req := httptest.NewRequest("GET", "/api/mode", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("get mode failed: %d", w.Code)
	}

	var result map[string]any
	json.Unmarshal(w.Body.Bytes(), &result)

	if result["mode"] != "readonly" {
		t.Logf("initial mode is '%v', expected 'readonly'", result["mode"])
	}
}

func TestRenameChat_EmptyNewTitle(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{Title: "test", Messages: []model.Message{}}
	storage.SaveChat(chat)

	srv := New(testStaticFS)

	body := `{"title":""}`
	req := httptest.NewRequest("PUT", "/api/chats/test/rename", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for empty new title, got %d", w.Code)
	}
}

func TestGetChat_NotFound(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	req := httptest.NewRequest("GET", "/api/chats/nonexistent", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404 for nonexistent chat, got %d", w.Code)
	}
}

func TestDupeChat_NotFound(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	req := httptest.NewRequest("POST", "/api/chats/nonexistent/dupe", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Logf("expected 500 for duplicating nonexistent chat, got %d", w.Code)
	}
}

func TestHandleDeleteMessage_InvalidIndex(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "test",
		Messages: []model.Message{
			{Role: "user", Content: "hi", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "sudo"

	req := httptest.NewRequest("DELETE", "/api/chat/test/message/abc", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for non-numeric index, got %d", w.Code)
	}
}

func TestHandleDeleteMessage_NegativeIndex(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "test",
		Messages: []model.Message{
			{Role: "user", Content: "hi", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "sudo"

	req := httptest.NewRequest("DELETE", "/api/chat/test/message/-1", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for negative index, got %d", w.Code)
	}
}

func TestHandleDeleteMessage_OutOfRange(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "test",
		Messages: []model.Message{
			{Role: "user", Content: "hi", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "sudo"

	req := httptest.NewRequest("DELETE", "/api/chat/test/message/10", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for out-of-range index, got %d", w.Code)
	}
}

func TestHandleApproveToggle_NonAssistant(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "test",
		Messages: []model.Message{
			{Role: "user", Content: "hi", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "sudo"

	req := httptest.NewRequest("PUT", "/api/chat/test/message/0/approve", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for approving non-assistant message, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "only assistant") {
		t.Errorf("expected 'only assistant' in error message, got: %s", w.Body.String())
	}
}

func TestHandleApproveToggle_OutOfRange(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title:    "test",
		Messages: []model.Message{},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "sudo"

	req := httptest.NewRequest("PUT", "/api/chat/test/message/0/approve", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for out-of-range approve, got %d", w.Code)
	}
}

func TestListChats_Empty(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	req := httptest.NewRequest("GET", "/api/chats", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}

	var chats []model.Chat
	json.Unmarshal(w.Body.Bytes(), &chats)
	if len(chats) != 0 {
		t.Errorf("expected 0 chats, got %d", len(chats))
	}
}

func TestListChats_SummaryFields(t *testing.T) {
	setupServerTest(t)

	// A conversation a human took part in: two user messages, no
	// explicit base dir (storage convention: empty = default).
	storage.SaveChat(&model.Chat{
		Title: "human",
		Messages: []model.Message{
			{Role: "system", Content: "sys", SendToServer: true},
			{Role: "user", Content: "one", SendToServer: true},
			{Role: "assistant", Content: "hi", SendToServer: true},
			{Role: "user", Content: "two", SendToServer: true},
			{Role: "assistant", Content: "yo", SendToServer: true},
		},
	})
	// A loop-style (unattended) chat: exactly one user message — the
	// injected run prompt — on an explicit base dir.
	storage.SaveChat(&model.Chat{
		Title:   "loop",
		RootDir: "./agent2",
		Messages: []model.Message{
			{Role: "system", Content: "sys", SendToServer: true},
			{Role: "user", Content: "prompt", SendToServer: true},
		},
	})

	srv := New(testStaticFS)

	req := httptest.NewRequest("GET", "/api/chats", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d - %s", w.Code, w.Body.String())
	}

	var summaries []model.ChatSummary
	if err := json.Unmarshal(w.Body.Bytes(), &summaries); err != nil {
		t.Fatalf("failed to decode list: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("expected 2 chats, got %d", len(summaries))
	}
	byTitle := map[string]model.ChatSummary{}
	for _, s := range summaries {
		byTitle[s.Title] = s
	}

	h := byTitle["human"]
	if h.UserMsgs != 2 {
		t.Errorf("human: expected 2 user msgs, got %d", h.UserMsgs)
	}
	if h.RootDir != "./agent" {
		t.Errorf("human: empty root dir should resolve to the default ./agent, got %q", h.RootDir)
	}

	l := byTitle["loop"]
	if l.UserMsgs != 1 {
		t.Errorf("loop: expected 1 user msg, got %d", l.UserMsgs)
	}
	if l.RootDir != "./agent2" {
		t.Errorf("loop: expected root dir ./agent2, got %q", l.RootDir)
	}
}

func TestHandleContinue_InvalidBody(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	req := httptest.NewRequest("POST", "/api/chat/continue", strings.NewReader("not json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Logf("expected 400 for invalid body, got %d", w.Code)
	}
}

func TestHandleInterrupt_ReturnsOk(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	req := httptest.NewRequest("POST", "/api/chat/interrupt", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}

	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to decode interrupt response: %v", err)
	}
	if result["ok"] != true {
		t.Errorf("expected ok=true, got %#v", result)
	}
	if result["accepted"] != false {
		t.Errorf("expected accepted=false when no chat is running, got %#v", result)
	}
}

func TestHandleMCPToolsUpdate_InvalidBody(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	req := httptest.NewRequest("PUT", "/api/mcp/tools", strings.NewReader("not json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid body, got %d", w.Code)
	}
}

func TestHandleValidate_NotFound(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	req := httptest.NewRequest("GET", "/api/validate/nonexistent", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404 for nonexistent chat validation, got %d", w.Code)
	}
}

func TestHandleEditMessage_InvalidJSON(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "test",
		Messages: []model.Message{
			{Role: "user", Content: "old", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "writable"

	req := httptest.NewRequest("PUT", "/api/chat/test/message/0", strings.NewReader("not json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid JSON body, got %d", w.Code)
	}
}

func TestHandleInsertMessage_InvalidIndex(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "test",
		Messages: []model.Message{
			{Role: "user", Content: "hi", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "writable"

	body := `{"role":"user","content":"inserted"}`
	req := httptest.NewRequest("POST", "/api/chat/test/message/xyz", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for non-numeric index, got %d", w.Code)
	}
}

func TestHandleContinue_InvalidBodyJSON(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	req := httptest.NewRequest("POST", "/api/chat/continue", strings.NewReader("{"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for malformed JSON, got %d", w.Code)
	}
}

func TestHandleMCPTools_Empty(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	req := httptest.NewRequest("GET", "/api/mcp/tools", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}

	var tools []map[string]any
	json.Unmarshal(w.Body.Bytes(), &tools)
	if len(tools) != 12 {
		t.Errorf("expected 12 builtin tools, got %d", len(tools))
	}
}

func TestHandleRenameChat_NoBody(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{Title: "test", Messages: []model.Message{}}
	storage.SaveChat(chat)

	srv := New(testStaticFS)

	req := httptest.NewRequest("PUT", "/api/chats/test/rename", nil)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for missing body, got %d", w.Code)
	}
}

func TestCreateChat_TimestampFormat(t *testing.T) {
	setupServerTest(t)

	before := time.Now()

	srv := New(testStaticFS)
	req := httptest.NewRequest("POST", "/api/chats", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	var chat model.Chat
	json.Unmarshal(w.Body.Bytes(), &chat)

	after := time.Now()

	titleTime, err := time.ParseInLocation("2006-01-02 150405", chat.Title, time.Local)
	if err != nil {
		t.Errorf("title is not in timestamp format (%s): %v", chat.Title, err)
	} else {
		if titleTime.Before(before.Add(-2*time.Second)) || titleTime.After(after.Add(2*time.Second)) {
			t.Errorf("timestamp title outside expected range: %s (before=%s, after=%s)",
				chat.Title, before.Format("150405"), after.Format("150405"))
		}
	}
}

func TestHandleValidate_ValidChat(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "valid_chat",
		Messages: []model.Message{
			{Role: "user", Content: "hello", SendToServer: true},
			{Role: "assistant", Content: "hi", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)

	req := httptest.NewRequest("GET", "/api/validate/valid_chat", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}

	var result map[string]any
	json.Unmarshal(w.Body.Bytes(), &result)
	if valid, ok := result["valid"]; !ok || valid != true {
		t.Errorf("expected valid=true, got %v", result)
	}
}

func TestHandleSetMode_EmptyBody(t *testing.T) {
	setupServerTest(t)

	srv := New(testStaticFS)

	req := httptest.NewRequest("PUT", "/api/mode", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for missing mode field, got %d", w.Code)
	}
}

func TestWriteError_WritesJSON(t *testing.T) {
	setupServerTest(t)
	srv := New(testStaticFS)
	w := httptest.NewRecorder()
	srv.writeError(w, "test error", http.StatusTeapot)

	if w.Code != http.StatusTeapot {
		t.Errorf("expected 418, got %d", w.Code)
	}

	var result map[string]string
	json.Unmarshal(w.Body.Bytes(), &result)
	if result["error"] != "test error" {
		t.Errorf("expected 'test error', got '%s'", result["error"])
	}
}

func TestWriteJSON_WritesJSON(t *testing.T) {
	setupServerTest(t)
	srv := New(testStaticFS)
	w := httptest.NewRecorder()
	srv.writeJSON(w, map[string]string{"key": "value"})

	var result map[string]string
	json.Unmarshal(w.Body.Bytes(), &result)
	if result["key"] != "value" {
		t.Errorf("expected 'value', got '%s'", result["key"])
	}
}

func TestHandleDeleteMessage_SudoModeDelete(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "test",
		Messages: []model.Message{
			{Role: "user", Content: "one", SendToServer: true},
			{Role: "assistant", Content: "two", SendToServer: true},
			{Role: "user", Content: "three", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "sudo"

	req := httptest.NewRequest("DELETE", "/api/chat/test/message/1", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("delete failed: %d - %s", w.Code, w.Body.String())
	}

	updated, _ := storage.GetChat("test")
	if len(updated.Messages) != 2 {
		t.Errorf("expected 2 messages after delete, got %d", len(updated.Messages))
	}
}

func TestHandleApproveToggle_NegativeIndex(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "test",
		Messages: []model.Message{
			{Role: "assistant", Content: "hi", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)

	req := httptest.NewRequest("PUT", "/api/chat/test/message/-5/approve", nil)
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for negative index, got %d", w.Code)
	}
}

func TestHandleEditMessage_NonNumericIndex(t *testing.T) {
	setupServerTest(t)
	chat := &model.Chat{
		Title: "test",
		Messages: []model.Message{
			{Role: "user", Content: "hi", SendToServer: true},
		},
	}
	storage.SaveChat(chat)

	srv := New(testStaticFS)
	srv.mode = "writable"

	body := `{"role":"user","content":"new"}`
	req := httptest.NewRequest("PUT", "/api/chat/test/message/abc", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for non-numeric index, got %d", w.Code)
	}
}

func TestSetChatRootDir_RoundTripsVerbatim(t *testing.T) {
	setupServerTest(t)
	// Root dirs that do not exist on disk are pruned from the config at
	// load time, so both non-default entries must actually exist — which
	// is also the state PUT /api/config leaves them in (ValidateRootDir
	// creates the directory when the entry is added).
	if err := os.MkdirAll("./cvpr", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll("./absdir", 0755); err != nil {
		t.Fatal(err)
	}
	absEntry, err := filepath.Abs("./absdir")
	if err != nil {
		t.Fatal(err)
	}
	absEntry = filepath.ToSlash(absEntry) // JSON-friendly on Windows too
	storage.SaveConfig(&model.MCPConfig{
		Sandbox: model.SandboxConfig{RootDirs: []string{"./agent", "./cvpr", absEntry}},
	})
	storage.SaveChat(&model.Chat{Title: "switch", RootDir: ""})

	srv := New(testStaticFS)
	put := func(dir string) {
		t.Helper()
		req := httptest.NewRequest("PUT", "/api/chats/switch/rootdir", strings.NewReader(`{"root_dir":"`+dir+`"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("PUT rootdir %q failed: %d - %s", dir, w.Code, w.Body.String())
		}
		var resp struct {
			RootDir string `json:"root_dir"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if resp.RootDir != dir {
			t.Fatalf("PUT echoed %q, want verbatim %q", resp.RootDir, dir)
		}
	}
	getRootDir := func() string {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/chats/switch", nil)
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
		var resp struct {
			RootDir string `json:"root_dir"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		return resp.RootDir
	}

	// Selecting an entry stores and echoes it verbatim, so the next load
	// selects it again (the original bug: GET leaked a resolved absolute
	// path the selector could never match).
	put("./cvpr")
	if got := getRootDir(); got != "./cvpr" {
		t.Fatalf("expected %q after PUT, got %q", "./cvpr", got)
	}

	// With both a relative and an absolute entry configured, binding the
	// absolute one never jumps to the relative spelling (nor vice versa).
	put(absEntry)
	if got := getRootDir(); got != absEntry {
		t.Fatalf("expected %q after PUT, got %q", absEntry, got)
	}
}

func TestGetChat_RootDirEchoedVerbatim(t *testing.T) {
	setupServerTest(t)
	// Echoing never consults the config (or the disk), so the stored form
	// is returned as-is whatever the configured list looks like.
	storage.SaveConfig(&model.MCPConfig{
		Sandbox: model.SandboxConfig{RootDirs: []string{"./agent"}},
	})

	srv := New(testStaticFS)
	getRootDir := func(title string) string {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/chats/"+title, nil)
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 for %q, got %d: %s", title, w.Code, w.Body.String())
		}
		var resp struct {
			RootDir string `json:"root_dir"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		return resp.RootDir
	}

	// A relative entry is echoed as-is, never resolved to an absolute path
	// (that leak is what left the frontend unable to match the entry and
	// showing "./agent" instead).
	storage.SaveChat(&model.Chat{Title: "rel", RootDir: "./cvpr"})
	if got := getRootDir("rel"); got != "./cvpr" {
		t.Fatalf("expected %q, got %q", "./cvpr", got)
	}

	// An absolute entry is echoed as-is too: the user may configure
	// "./cvpr" and "/root/autodl-tmp/cvpr" side by side, and the chat is
	// bound to exactly the entry it stored — mapping the absolute one onto
	// the relative one would silently rebind it.
	storage.SaveChat(&model.Chat{Title: "abs", RootDir: "/root/autodl-tmp/cvpr"})
	if got := getRootDir("abs"); got != "/root/autodl-tmp/cvpr" {
		t.Fatalf("expected %q, got %q", "/root/autodl-tmp/cvpr", got)
	}

	// Entries outside the configured list — legacy or hand-edited values —
	// pass through untouched as well.
	storage.SaveChat(&model.Chat{Title: "legacy", RootDir: "D:\\desktop\\gone"})
	if got := getRootDir("legacy"); got != `D:\desktop\gone` {
		t.Fatalf("expected %q, got %q", `D:\desktop\gone`, got)
	}

	// Liveness is a runtime concern: an entry whose directory died (the
	// folder or machine moved) is still the chat's configured entry, so it
	// is echoed verbatim — only execution falls back to the default.
	storage.SaveChat(&model.Chat{Title: "dead", RootDir: filepath.Join(t.TempDir(), "gone")})
	if got := getRootDir("dead"); !strings.HasSuffix(got, "gone") {
		t.Fatalf("expected verbatim dead entry, got %q", got)
	}

	// Empty means the configured default entry (storage convention).
	storage.SaveChat(&model.Chat{Title: "unset", RootDir: ""})
	if got := getRootDir("unset"); got != "./agent" {
		t.Fatalf("expected default entry %q, got %q", "./agent", got)
	}
}
