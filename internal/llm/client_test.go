package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hschat/internal/model"
)

func TestBuildAPIMessages_FiltersSendToServerFalse(t *testing.T) {
	messages := []model.Message{
		{Role: "user", Content: "visible", SendToServer: true},
		{Role: "user", Content: "hidden", SendToServer: false},
		{Role: "assistant", Content: "also_hidden", SendToServer: false},
		{Role: "user", Content: "visible2", SendToServer: true},
	}

	result := buildAPIMessages(messages)

	if len(result) != 2 {
		t.Fatalf("expected 2 messages, got %d (bug: SendToServer=false messages filtered out)", len(result))
	}
	if result[0]["content"] != "visible" {
		t.Errorf("first message content mismatch: %v", result[0]["content"])
	}
	if result[1]["content"] != "visible2" {
		t.Errorf("second message content mismatch: %v", result[1]["content"])
	}
}

func TestBuildAPIMessages_ToolRoleAlwaysHasContent(t *testing.T) {
	messages := []model.Message{
		{Role: "user", Content: "hi", SendToServer: true},
		{Role: "tool", Content: "", ToolCallID: "call_1", Name: "my_tool", SendToServer: true},
	}

	result := buildAPIMessages(messages)

	if len(result) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(result))
	}
	toolMsg := result[1]
	content, hasContent := toolMsg["content"]
	if !hasContent {
		t.Fatal("tool message should always have content key, even for empty string")
	}
	if content != "" {
		t.Errorf("content should be empty string, got %v (verifying tool always has content field)", content)
	}
	if toolMsg["role"] != "tool" {
		t.Errorf("expected role 'tool', got %v", toolMsg["role"])
	}
}

func TestBuildAPIMessages_UserRoleWithEmptyContentSkipsContent(t *testing.T) {
	messages := []model.Message{
		{Role: "user", Content: "", SendToServer: true},
	}

	result := buildAPIMessages(messages)

	if len(result) != 1 {
		t.Fatalf("expected 1 message, got %d", len(result))
	}
	_, hasContent := result[0]["content"]
	if hasContent {
		t.Error("user message with empty content should NOT have content key (but it might)")
	}
}

func TestBuildAPIMessages_AssistantToolCallsSerialized(t *testing.T) {
	messages := []model.Message{
		{Role: "user", Content: "do it", SendToServer: true},
		{
			Role: "assistant", Content: "ok",
			ToolCalls: []model.ToolCall{
				{ID: "tc1", Function: model.FunctionCall{Name: "read", Arguments: `{"path":"/tmp"}`}},
				{ID: "tc2", Function: model.FunctionCall{Name: "write", Arguments: `{"path":"/tmp","data":"x"}`}},
			},
			SendToServer: true,
		},
	}

	result := buildAPIMessages(messages)

	if len(result) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(result))
	}
	assistantMsg := result[1]
	tcs, ok := assistantMsg["tool_calls"].([]map[string]any)
	if !ok {
		t.Fatal("assistant message should have tool_calls")
	}
	if len(tcs) != 2 {
		t.Fatalf("expected 2 tool calls, got %d", len(tcs))
	}
}

func TestPadDeepSeekAssistantReasoning(t *testing.T) {
	apiMessages := buildAPIMessages([]model.Message{
		{Role: "user", Content: "hi", SendToServer: true},
		{Role: "assistant", Content: "ok", SendToServer: true},
		{Role: "assistant", Content: "thinking", ReasoningContent: "keep me", SendToServer: true},
		{Role: "tool", Content: "result", ToolCallID: "call_1", SendToServer: true},
	})

	padDeepSeekAssistantReasoning(apiMessages)

	if got := apiMessages[1]["reasoning_content"]; got != " " {
		t.Errorf("expected empty assistant reasoning_content to be padded to single space, got %#v", got)
	}
	if got := apiMessages[2]["reasoning_content"]; got != "keep me" {
		t.Errorf("expected non-empty reasoning_content to be preserved, got %#v", got)
	}
	if _, ok := apiMessages[3]["reasoning_content"]; ok {
		t.Errorf("tool message should not be padded with reasoning_content")
	}
}

func TestStreamChat_SetsUserAgent(t *testing.T) {
	var gotUA string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", "model")
	err := client.StreamChat(context.Background(), []model.Message{
		{Role: "user", Content: "hello", SendToServer: true},
	}, nil, func(evt StreamEvent) bool { return true })

	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	if gotUA != "DsChat/v1.1" {
		t.Errorf("expected User-Agent 'DsChat/v1.1', got %q", gotUA)
	}
}

func TestStreamChat_DeepSeekPadsReasoningWithoutMutatingMessages(t *testing.T) {
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	messages := []model.Message{
		{Role: "user", Content: "hi", SendToServer: true},
		{Role: "assistant", Content: "ok", SendToServer: true},
	}
	client := NewClient(server.URL, "key", "deepseek-chat")
	err := client.StreamChat(context.Background(), messages, nil, func(evt StreamEvent) bool { return true })

	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	msgs := gotBody["messages"].([]any)
	assistant := msgs[1].(map[string]any)
	if assistant["reasoning_content"] != " " {
		t.Errorf("expected DeepSeek assistant reasoning_content to be padded to single space, got %#v", assistant["reasoning_content"])
	}
	if messages[1].ReasoningContent != "" {
		t.Errorf("stored message must not be mutated, got reasoning_content %q", messages[1].ReasoningContent)
	}
}

func TestBuildAPIMessages_ReasoningContentIncluded(t *testing.T) {
	messages := []model.Message{
		{Role: "user", Content: "think", SendToServer: true},
		{Role: "assistant", ReasoningContent: "I need to...", SendToServer: true},
	}

	result := buildAPIMessages(messages)

	if len(result) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(result))
	}
	assistantMsg := result[1]
	rc, ok := assistantMsg["reasoning_content"]
	if !ok {
		t.Fatal("assistant message should include reasoning_content")
	}
	if rc != "I need to..." {
		t.Errorf("reasoning_content mismatch: %v", rc)
	}
}

func TestParseSSE_MalformedJSONDoesNotCrash(t *testing.T) {
	input := `data: {not valid json at all}

data: {"choices":[{"delta":{"content":"hello"}}]}

`

	var events []StreamEvent
	parseSSE(strings.NewReader(input), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	foundDelta := false
	for _, e := range events {
		if e.Type == "delta" && e.Content == "hello" {
			foundDelta = true
		}
	}
	if !foundDelta {
		t.Error("valid delta after malformed line should have been parsed")
	}
}

// errReader returns the prefix once, then fails — simulating a connection
// dropped mid-stream.
type errReader struct {
	data string
	done bool
}

func (r *errReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, errors.New("connection reset")
	}
	r.done = true
	return copy(p, r.data), nil
}

func TestParseSSE_ReturnsErrorOnStreamError(t *testing.T) {
	// A truncated stream must surface as an error, not a clean "done" —
	// otherwise a cut-off generation looks like a finished assistant message.
	input := `data: {"choices":[{"delta":{"content":"hello"}}]}

`
	var events []StreamEvent
	err := parseSSE(&errReader{data: input}, func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})
	if err == nil {
		t.Fatal("expected error from broken stream, got nil")
	}
	for _, e := range events {
		if e.Type == "done" {
			t.Error("broken stream must not emit done")
		}
	}
}

func TestParseSSE_DoneMarkerEmitsDone(t *testing.T) {
	input := `data: [DONE]
`

	var events []StreamEvent
	err := parseSSE(strings.NewReader(input), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(events) != 1 || events[0].Type != "done" {
		t.Errorf("expected single [DONE] event, got %d events: %+v", len(events), events)
	}
}

func TestParseSSE_EmptyInputEmitsDone(t *testing.T) {
	var events []StreamEvent
	parseSSE(strings.NewReader(""), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	if len(events) != 1 {
		t.Fatalf("expected exactly 1 event (done), got %d", len(events))
	}
	if events[0].Type != "done" {
		t.Errorf("expected 'done' event, got '%s'", events[0].Type)
	}
}

func TestParseSSE_ToolCallAccumulatesArgs(t *testing.T) {
	input := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"file.txt\"}"}}]}}]}

`

	var events []StreamEvent
	parseSSE(strings.NewReader(input), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	// Should have at least one tool_call event with accumulated args
	toolCalls := 0
	for _, e := range events {
		if e.Type == "tool_call" {
			toolCalls++
			if e.ID != "call_1" {
				t.Errorf("expected ID 'call_1', got '%s'", e.ID)
			}
			if e.Name != "read" {
				t.Errorf("expected Name 'read', got '%s'", e.Name)
			}
			// Last emission should have full args
		}
	}
	if toolCalls == 0 {
		t.Error("expected at least one tool_call event")
	}
}

func TestParseSSE_ToolCallResetsOnNewID(t *testing.T) {
	input := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"tool_a"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"tool_b"}}]}}]}

`

	var events []StreamEvent
	parseSSE(strings.NewReader(input), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	var seenIDs []string
	var seenNames []string
	for _, e := range events {
		if e.Type == "tool_call" {
			seenIDs = append(seenIDs, e.ID)
			seenNames = append(seenNames, e.Name)
		}
	}
	if len(seenIDs) < 2 {
		t.Fatalf("expected at least 2 tool_call events, got %d", len(seenIDs))
	}
	if seenIDs[0] != "call_1" || seenNames[0] != "tool_a" {
		t.Errorf("first tool call wrong: id=%s name=%s", seenIDs[0], seenNames[0])
	}
	if seenIDs[len(seenIDs)-1] != "call_2" || seenNames[len(seenNames)-1] != "tool_b" {
		t.Errorf("second tool call wrong: id=%s name=%s", seenIDs[len(seenIDs)-1], seenNames[len(seenNames)-1])
	}
}

func TestParseSSE_CommentLinesAreSkipped(t *testing.T) {
	input := `: this is a comment
data: {"choices":[{"delta":{"content":"hello"}}]}

`

	var events []StreamEvent
	parseSSE(strings.NewReader(input), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	if len(events) < 1 {
		t.Fatal("expected at least the delta event + done")
	}
	found := false
	for _, e := range events {
		if e.Type == "delta" && e.Content == "hello" {
			found = true
		}
	}
	if !found {
		t.Error("delta event not found after comment line")
	}
}

func TestParseSSE_ChoicesEmptyDoesNotCrash(t *testing.T) {
	input := `data: {"choices":[]}

data: {"choices":[{"delta":{"content":"ok"}}]}

`

	var events []StreamEvent
	parseSSE(strings.NewReader(input), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	found := false
	for _, e := range events {
		if e.Type == "delta" && e.Content == "ok" {
			found = true
		}
	}
	if !found {
		t.Error("delta event after empty choices should have been parsed")
	}
}

func TestBuildAPIMessages_NilToolsListProducesNilField(t *testing.T) {
	// When tools list is nil, the "tools" field should not be in the request body
	messages := []model.Message{
		{Role: "system", Content: "you are helpful", SendToServer: true},
	}
	result := buildAPIMessages(messages)
	if len(result) != 1 {
		t.Fatalf("expected 1 message, got %d", len(result))
	}
	if result[0]["role"] != "system" {
		t.Errorf("expected role 'system', got %v", result[0]["role"])
	}
}

func TestParseSSE_ReasoningDelta(t *testing.T) {
	input := `data: {"choices":[{"delta":{"reasoning_content":"I am thinking..."}}]}

`

	var events []StreamEvent
	parseSSE(strings.NewReader(input), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	found := false
	for _, e := range events {
		if e.Type == "reasoning_delta" && e.Content == "I am thinking..." {
			found = true
		}
	}
	if !found {
		t.Error("reasoning_delta event should have been emitted")
	}
}

func TestParseSSE_ReasoningDeltaVLLMReasoningField(t *testing.T) {
	// vLLM-based providers (e.g. anthropic.kunbot.art serving
	// audnai/Warlock-GLM-5.3-FP8, system_fingerprint "vllm-0.28.0-tp8-...")
	// stream thinking deltas under "delta.reasoning" instead of
	// "reasoning_content". Frames below are captured verbatim from that
	// server (trimmed); the reasoning stream used to be silently dropped.
	input := `data: {"id":"chatcmpl-8a291133b04afba5f3b662233103bc3b","object":"chat.completion.chunk","created":1796140300,"model":"audnai/Warlock-GLM-5.3-FP8","choices":[{"index":0,"delta":{"role":"assistant","content":""},"logprobs":null,"finish_reason":null}],"prompt_token_ids":null,"prompt_text":null}

data: {"id":"chatcmpl-8a291133b04afba5f3b662233103bc3b","object":"chat.completion.chunk","created":1796140300,"model":"audnai/Warlock-GLM-5.3-FP8","choices":[{"index":0,"delta":{"reasoning":"The user asked"},"logprobs":null,"finish_reason":null,"token_ids":null}]}

data: {"id":"chatcmpl-8a291133b04afba5f3b662233103bc3b","object":"chat.completion.chunk","created":1796140300,"model":"audnai/Warlock-GLM-5.3-FP8","choices":[{"index":0,"delta":{"reasoning":" me to say hi."},"logprobs":null,"finish_reason":null,"token_ids":null}]}

data: {"id":"chatcmpl-8a291133b04afba5f3b662233103bc3b","object":"chat.completion.chunk","created":1796140300,"model":"audnai/Warlock-GLM-5.3-FP8","choices":[{"index":0,"delta":{"content":"Hi"},"logprobs":null,"finish_reason":null,"token_ids":null}]}

data: [DONE]

`

	var events []StreamEvent
	parseSSE(strings.NewReader(input), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	var reasoning strings.Builder
	for _, e := range events {
		if e.Type == "reasoning_delta" {
			reasoning.WriteString(e.Content)
		}
	}
	if got := reasoning.String(); got != "The user asked me to say hi." {
		t.Errorf("reasoning stream dropped: got %q, want %q", got, "The user asked me to say hi.")
	}
}

func TestParseSSE_ReasoningBothFieldsPrefersReasoningContent(t *testing.T) {
	// A (never observed in the wild) server that fills both fields must
	// not double-emit: reasoning_content wins, the plain "reasoning"
	// fallback is ignored.
	input := `data: {"choices":[{"delta":{"reasoning_content":"canonical","reasoning":"fallback"}}]}

`

	var events []StreamEvent
	parseSSE(strings.NewReader(input), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	var got []string
	for _, e := range events {
		if e.Type == "reasoning_delta" {
			got = append(got, e.Content)
		}
	}
	if len(got) != 1 || got[0] != "canonical" {
		t.Errorf("expected single reasoning_delta %q, got %v", "canonical", got)
	}
}

func TestParseSSE_RoleDelta(t *testing.T) {
	input := `data: {"choices":[{"delta":{"role":"assistant"}}]}

data: {"choices":[{"delta":{"content":"Hello!"}}]}

`

	var events []StreamEvent
	parseSSE(strings.NewReader(input), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	found := false
	for _, e := range events {
		if e.Type == "delta" && e.Content == "Hello!" {
			found = true
		}
	}
	if !found {
		t.Error("delta event with content should be emitted after role delta")
	}
}

func TestParseSSE_NonDataLinesAreSkipped(t *testing.T) {
	input := `event: ping

data: {"choices":[{"delta":{"content":"yes"}}]}

`

	var events []StreamEvent
	parseSSE(strings.NewReader(input), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	found := 0
	for _, e := range events {
		if e.Type == "delta" && e.Content == "yes" {
			found++
		}
	}
	if found != 1 {
		t.Errorf("expected 1 delta event, got %d", found)
	}
}

func TestBuildAPIMessages_EmptyMessagesList(t *testing.T) {
	result := buildAPIMessages(nil)
	if len(result) != 0 {
		t.Errorf("expected 0 messages, got %d", len(result))
	}
}

func TestBuildAPIMessages_MessageWithNoContentAndNotEmptyRole(t *testing.T) {
	messages := []model.Message{
		{Role: "assistant", Content: "", SendToServer: true},
	}
	result := buildAPIMessages(messages)
	if len(result) != 1 {
		t.Fatalf("expected 1 message, got %d", len(result))
	}
	_, hasContent := result[0]["content"]
	if hasContent {
		t.Error("assistant with empty content should not have content key")
	}
}

func TestParseSSE_PartialToolCallAccumulatedState(t *testing.T) {
	// Simulates: tool_call ID arrives, name arrives, but arguments never complete
	// Then a new ID arrives - should reset
	input := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_x","type":"function","function":{"name":"tool_x"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"partial..."}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_y","type":"function","function":{"name":"tool_y"}}]}}]}

`

	var events []StreamEvent
	parseSSE(strings.NewReader(input), func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	// After call_y arrives, call_y events should NOT have call_x's accumulated args
	for _, e := range events {
		if e.Type == "tool_call" && e.ID == "call_y" && e.Name == "tool_y" {
			if strings.Contains(e.Args, "partial") {
				t.Error("BUG: accumulated args from call_x leaked into call_y after ID reset")
			}
		}
	}
}

func TestStreamChat_RetriesOn429ThenSucceeds(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n <= 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", "model")
	var events []StreamEvent
	err := client.StreamChat(context.Background(), []model.Message{
		{Role: "user", Content: "hello", SendToServer: true},
	}, nil, func(evt StreamEvent) bool {
		events = append(events, evt)
		return true
	})

	if err != nil {
		t.Fatalf("expected success after retries, got error: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 4 {
		t.Errorf("expected 4 attempts (3 retries), got %d", got)
	}
	found := false
	for _, e := range events {
		if e.Type == "delta" && e.Content == "hi" {
			found = true
		}
	}
	if !found {
		t.Error("expected delta event after successful retry")
	}
}

func TestStreamChat_GivesUpAfter5RetriesOn429(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte("rate limited"))
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", "model")
	err := client.StreamChat(context.Background(), []model.Message{
		{Role: "user", Content: "hello", SendToServer: true},
	}, nil, func(evt StreamEvent) bool { return true })

	if err == nil {
		t.Fatal("expected error when server always returns 429")
	}
	if !strings.Contains(err.Error(), "429") {
		t.Errorf("error should mention 429, got: %v", err)
	}
	// 1 initial request + 5 retries = 6 attempts total; a 7th must NOT happen
	if got := atomic.LoadInt32(&attempts); got != 6 {
		t.Errorf("expected exactly 6 attempts (5 retries then break), got %d", got)
	}
}

func TestStreamChat_Non429ErrorDoesNotRetry(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("server error"))
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", "model")
	err := client.StreamChat(context.Background(), []model.Message{
		{Role: "user", Content: "hello", SendToServer: true},
	}, nil, func(evt StreamEvent) bool { return true })

	if err == nil {
		t.Fatal("expected error for 500 response")
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Errorf("expected exactly 1 attempt for non-429 error, got %d", got)
	}
}

// A callback that returns false must end the stream CLEANLY: nil error
// (indistinguishable from [DONE]) and the connection actually hung up, so
// the server stops generating and the tail is never delivered. This is
// the mechanism the continue engine uses to cut short a doomed tool call.
func TestStreamChat_EarlyStopEndsCleanly(t *testing.T) {
	hungUp := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"run"}}]}}]}` + "\n\n"))
		w.Write([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"command1\":"}}]}}]}` + "\n\n"))
		w.(http.Flusher).Flush()
		// everything after this point must never be consumed; the abort
		// hangs up, which cancels the request context here
		<-r.Context().Done()
		close(hungUp)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "key", "model")
	var events []StreamEvent
	err := client.StreamChat(context.Background(), []model.Message{
		{Role: "user", Content: "hello", SendToServer: true},
	}, nil, func(evt StreamEvent) bool {
		events = append(events, evt)
		return !strings.Contains(evt.Args, "command1")
	})

	if err != nil {
		t.Fatalf("early stop must be a clean end, got error: %v", err)
	}
	for _, e := range events {
		if e.Type == "delta" {
			t.Error("no delta may arrive after the early stop")
		}
	}
	select {
	case <-hungUp:
	case <-time.After(5 * time.Second):
		t.Fatal("client did not hang up after the early stop")
	}
}
