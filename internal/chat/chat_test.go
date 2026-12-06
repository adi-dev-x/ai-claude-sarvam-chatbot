package chat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/option"

	"aichatbot/internal/appconfig"
	"aichatbot/internal/backend"
	"aichatbot/internal/rag"
)

// testTask loads a task with a backend read, a backend action and a RAG tool through the
// real config loader, so defaults are applied as in production.
func testTask(t *testing.T) *appconfig.Task {
	t.Helper()
	dir := t.TempDir()
	config := `{"apps": {"demo": {
		"task": {
			"system_prompt": "You help.",
			"backend": {"base_url": "http://backend.invalid"},
			"tools": [
				{"name": "fleet_status", "endpoint": "fleet-status", "description": "Units now."},
				{"name": "book_unit", "method": "POST", "endpoint": "bookings", "description": "Book a unit.",
				 "input_schema": {"type": "object", "properties": {"unit": {"type": "string"}, "days": {"type": "integer", "minimum": 1}},
				                  "required": ["unit", "days"], "additionalProperties": false}},
				{"name": "search_knowledge", "source": "rag", "description": "Search the documents."}
			]
		},
		"rag": {"base_url": "http://rag.invalid"}
	}}}`
	path := filepath.Join(dir, "apps.json")
	if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := appconfig.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Apps["demo"].Task
}

type fakeBackend struct {
	mu    sync.Mutex
	calls []string // "METHOD endpoint input"
	delay time.Duration
}

func (f *fakeBackend) Call(ctx context.Context, method, endpoint string, input json.RawMessage) (json.RawMessage, error) {
	f.mu.Lock()
	f.calls = append(f.calls, method+" "+endpoint+" "+string(input))
	f.mu.Unlock()
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return json.RawMessage(`{"available": 12}`), nil
}

type fakeRAG struct {
	mu        sync.Mutex
	questions []string
}

func (f *fakeRAG) Query(ctx context.Context, question string) (*rag.Response, error) {
	f.mu.Lock()
	f.questions = append(f.questions, question)
	f.mu.Unlock()
	return &rag.Response{Success: true, Answer: "Cardiology covers **heart** checks [Guide.pdf, p. 3]."}, nil
}

// fakeClaude answers the first request with the given tool calls and the next with text,
// keeping each request body.
type fakeClaude struct {
	mu        sync.Mutex
	requests  []map[string]any
	toolCalls string
}

func (f *fakeClaude) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var request map[string]any
	_ = json.Unmarshal(body, &request)
	f.mu.Lock()
	f.requests = append(f.requests, request)
	n := len(f.requests)
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if n == 1 {
		_, _ = w.Write([]byte(`{"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-opus-5-5",
			"content": [` + f.toolCalls + `], "stop_reason": "tool_use", "usage": {"input_tokens": 1, "output_tokens": 1}}`))
		return
	}
	_, _ = w.Write([]byte(`{"id": "msg_2", "type": "message", "role": "assistant", "model": "claude-opus-5-5",
		"content": [{"type": "text", "text": "12 units are free, and cardiology covers heart checks."}],
		"stop_reason": "end_turn", "usage": {"input_tokens": 1, "output_tokens": 1}}`))
}

// toolResults returns the tool_result blocks of the second request, by tool_use_id.
func (f *fakeClaude) toolResults(t *testing.T) map[string]map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) != 2 {
		t.Fatalf("Claude got %d requests, want 2", len(f.requests))
	}
	messages, _ := f.requests[1]["messages"].([]any)
	last, _ := messages[len(messages)-1].(map[string]any)
	content, _ := last["content"].([]any)
	results := map[string]map[string]any{}
	for _, block := range content {
		b, _ := block.(map[string]any)
		if b["type"] == "tool_result" {
			results[b["tool_use_id"].(string)] = b
		}
	}
	return results
}

func newTestBot(t *testing.T, claude http.Handler, sources Sources) *Bot {
	t.Helper()
	server := httptest.NewServer(claude)
	t.Cleanup(server.Close)
	bot, err := New("test-key", testTask(t), sources, option.WithBaseURL(server.URL), option.WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	return bot
}

// TestRunMultipleTools: one question needs live data and documents; Claude calls a backend
// tool and the RAG tool in one turn and combines the results.
func TestRunMultipleTools(t *testing.T) {
	claude := &fakeClaude{toolCalls: `
		{"type": "tool_use", "id": "toolu_1", "name": "fleet_status", "input": {}},
		{"type": "tool_use", "id": "toolu_2", "name": "search_knowledge", "input": {"query": "What does cardiology cover?"}}`}
	backendFake, ragFake := &fakeBackend{}, &fakeRAG{}
	bot := newTestBot(t, claude, Sources{Backend: backendFake, RAG: ragFake})

	result, err := bot.Run(context.Background(), Request{Question: "Free units, and what does cardiology cover?", ReplyLanguage: "English"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Answer != "12 units are free, and cardiology covers heart checks." {
		t.Errorf("answer = %q", result.Answer)
	}
	if result.Intent != IntentCombined || len(result.ToolCalls) != 2 {
		t.Errorf("intent = %s, calls = %+v", result.Intent, result.ToolCalls)
	}
	for _, call := range result.ToolCalls {
		if !call.OK {
			t.Errorf("call %s failed: %s", call.Name, call.Error)
		}
	}
	if len(backendFake.calls) != 1 || backendFake.calls[0] != "GET fleet-status {}" {
		t.Errorf("backend calls = %q", backendFake.calls)
	}
	if len(ragFake.questions) != 1 || ragFake.questions[0] != "What does cardiology cover?" {
		t.Errorf("rag questions = %q", ragFake.questions)
	}

	results := claude.toolResults(t)
	if len(results) != 2 {
		t.Fatalf("tool results = %v", results)
	}
	text := func(id string) string {
		content, _ := results[id]["content"].([]any)
		block, _ := content[0].(map[string]any)
		s, _ := block["text"].(string)
		return s
	}
	if text("toolu_1") != `{"available": 12}` {
		t.Errorf("backend result = %q", text("toolu_1"))
	}
	if text("toolu_2") != "Cardiology covers heart checks." {
		t.Errorf("rag result = %q, want citations and markdown removed", text("toolu_2"))
	}

	// The system prompt and every configured tool reach Claude.
	first := claude.requests[0]
	if tools, _ := first["tools"].([]any); len(tools) != 3 {
		t.Errorf("Claude got %d tools, want 3", len(tools))
	}
}

// TestRunInvalidToolInput: an input that breaks the schema is refused before the backend
// is called, and Claude gets an error result.
func TestRunInvalidToolInput(t *testing.T) {
	claude := &fakeClaude{toolCalls: `
		{"type": "tool_use", "id": "toolu_1", "name": "book_unit", "input": {"unit": "M-12", "days": 0, "price": 1}}`}
	backendFake := &fakeBackend{}
	bot := newTestBot(t, claude, Sources{Backend: backendFake, RAG: &fakeRAG{}})

	result, err := bot.Run(context.Background(), Request{Question: "Book M-12", ReplyLanguage: "English"})
	if err != nil {
		t.Fatal(err)
	}
	if len(backendFake.calls) != 0 {
		t.Errorf("backend was called: %q", backendFake.calls)
	}
	if len(result.ToolCalls) != 1 || result.ToolCalls[0].OK || !strings.Contains(result.ToolCalls[0].Error, "invalid tool input") {
		t.Errorf("calls = %+v", result.ToolCalls)
	}
	if result.Intent != IntentAction {
		t.Errorf("intent = %s, want action", result.Intent)
	}
	if r := claude.toolResults(t)["toolu_1"]; r["is_error"] != true {
		t.Errorf("tool result = %v, want is_error", r)
	}
}

// TestRunToolTimeout: a backend slower than the request's deadline fails the request
// rather than hanging, and the call is still reported.
func TestRunToolTimeout(t *testing.T) {
	claude := &fakeClaude{toolCalls: `{"type": "tool_use", "id": "toolu_1", "name": "fleet_status", "input": {}}`}
	bot := newTestBot(t, claude, Sources{Backend: &fakeBackend{delay: time.Second}, RAG: &fakeRAG{}})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	result, err := bot.Run(ctx, Request{Question: "Free units?", ReplyLanguage: "English"})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want deadline exceeded", err)
	}
	if time.Since(start) > 900*time.Millisecond {
		t.Errorf("Run took %v; the deadline was not honoured", time.Since(start))
	}
	if result == nil || len(result.ToolCalls) != 1 || result.ToolCalls[0].OK {
		t.Errorf("result = %+v, want the failed call listed", result)
	}
}

// TestToolsFromRepoConfig builds the irrl tools from config/apps.json and runs one against
// a fake rental app, checking the schema Claude sees and the request the tool sends.
func TestToolsFromRepoConfig(t *testing.T) {
	var gotPath, gotQuery, gotKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotKey = r.URL.Path, r.URL.RawQuery, r.Header.Get("X-Chatbot-Key")
		_, _ = w.Write([]byte(`{"msg": "success", "data": {"rental_income": 1000}}`))
	}))
	defer server.Close()

	t.Setenv("BACKEND_URL", server.URL+"/api")
	t.Setenv("BACKEND_API_KEY", "secret")
	cfg, err := appconfig.Load("../../config/apps.json")
	if err != nil {
		t.Fatal(err)
	}
	task := cfg.Apps["irrl"].Task
	bot, err := New("unused", task, Sources{Backend: backend.NewClient("irrl", *task.Backend)})
	if err != nil {
		t.Fatal(err)
	}
	if len(bot.anthropicTools) != len(task.Tools) {
		t.Fatalf("built %d tools, want %d", len(bot.anthropicTools), len(task.Tools))
	}

	snapshot := bot.anthropicTools[0]
	if snapshot.Name() != "business_snapshot" {
		t.Fatalf("first tool = %s", snapshot.Name())
	}
	schema, err := json.Marshal(snapshot.InputSchema())
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Type                 string                       `json:"type"`
		Required             []string                     `json:"required"`
		AdditionalProperties *bool                        `json:"additionalProperties"`
		Properties           map[string]map[string]string `json:"properties"`
	}
	if err := json.Unmarshal(schema, &s); err != nil {
		t.Fatal(err)
	}
	if s.Type != "object" || len(s.Required) != 2 || s.AdditionalProperties == nil || *s.AdditionalProperties ||
		s.Properties["from"]["description"] != "First day of the period, YYYY-MM-DD" {
		t.Errorf("schema = %s", schema)
	}

	ctx, calls := withCallLog(context.Background())
	result, err := snapshot.Execute(ctx, json.RawMessage(`{"from": "2026-11-01", "to": "2026-11-30"}`))
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/irrl/chat-reports/snapshot" || gotQuery != "from=2026-11-01&to=2026-11-30" || gotKey != "secret" {
		t.Errorf("request = %s?%s key=%q", gotPath, gotQuery, gotKey)
	}
	if len(result) != 1 || result[0].OfText == nil || result[0].OfText.Text != `{"rental_income": 1000}` {
		t.Errorf("result = %+v", result)
	}
	if list := calls.list(); len(list) != 1 || list[0].Name != "business_snapshot" || list[0].Source != "backend" || !list[0].OK {
		t.Errorf("recorded calls = %+v", list)
	}

	// A wrong input never reaches the rental app.
	gotPath = ""
	if _, err := snapshot.Execute(ctx, json.RawMessage(`{"from": "2026-11-01"}`)); err == nil || !strings.Contains(err.Error(), "input.to is required") {
		t.Errorf("missing field error = %v", err)
	}
	if gotPath != "" {
		t.Error("an invalid input reached the backend")
	}
}

func TestIntentOf(t *testing.T) {
	read := ToolCall{Source: "backend"}
	action := ToolCall{Source: "backend", Action: true}
	knowledge := ToolCall{Source: "rag"}
	for _, tt := range []struct {
		calls []ToolCall
		want  string
	}{
		{nil, IntentNone},
		{[]ToolCall{read, read}, IntentLiveData},
		{[]ToolCall{knowledge}, IntentKnowledge},
		{[]ToolCall{read, knowledge}, IntentCombined},
		{[]ToolCall{knowledge, action}, IntentAction},
	} {
		if got := intentOf(tt.calls); got != tt.want {
			t.Errorf("intentOf(%+v) = %s, want %s", tt.calls, got, tt.want)
		}
	}
}

func TestTruncateRows(t *testing.T) {
	rows := make([]int, chatMaxRows+5)
	data, _ := json.Marshal(rows)
	var out struct {
		Rows      []int `json:"rows"`
		TotalRows int   `json:"total_rows"`
	}
	if err := json.Unmarshal([]byte(truncateRows(data)), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Rows) != chatMaxRows || out.TotalRows != chatMaxRows+5 {
		t.Errorf("rows = %d total = %d", len(out.Rows), out.TotalRows)
	}
}

// TestRunHistory: earlier exchanges go to Claude as alternating turns before the question.
func TestRunHistory(t *testing.T) {
	claude := &fakeClaude{toolCalls: `{"type": "tool_use", "id": "toolu_1", "name": "fleet_status", "input": {}}`}
	bot := newTestBot(t, claude, Sources{Backend: &fakeBackend{}, RAG: &fakeRAG{}})

	_, err := bot.Run(context.Background(), Request{
		Question:      "And last month?",
		ReplyLanguage: "English",
		History: []Exchange{
			{Question: "Income this month?", Answer: "Rs 40,000."},
			{Question: "", Answer: "skipped: no question"},
			{Question: "Which item earned most?", Answer: "Scaffolding."},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	claude.mu.Lock()
	messages, _ := claude.requests[0]["messages"].([]any)
	claude.mu.Unlock()
	want := []struct{ role, text string }{
		{"user", "Income this month?"}, {"assistant", "Rs 40,000."},
		{"user", "Which item earned most?"}, {"assistant", "Scaffolding."},
		{"user", "Question: And last month?"},
	}
	if len(messages) != len(want) {
		t.Fatalf("%d messages: %v", len(messages), messages)
	}
	for i, w := range want {
		m := messages[i].(map[string]any)
		text := m["content"].([]any)[0].(map[string]any)["text"].(string)
		if m["role"] != w.role || !strings.Contains(text, w.text) {
			t.Errorf("message %d = %s %q, want %s %q", i, m["role"], text, w.role, w.text)
		}
	}
}

// failingRAG is a RAG service that is down.
type failingRAG struct{ calls int }

func (f *failingRAG) Query(ctx context.Context, question string) (*rag.Response, error) {
	f.calls++
	return nil, errors.New("rag service unreachable")
}

// firstPrompt returns the text of the last message in Claude's first request: the question.
func (f *fakeClaude) firstPrompt(t *testing.T) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	messages, _ := f.requests[0]["messages"].([]any)
	last := messages[len(messages)-1].(map[string]any)
	return last["content"].([]any)[0].(map[string]any)["text"].(string)
}

func ragFirstBot(t *testing.T, claude http.Handler, knowledge KnowledgeSearcher) *Bot {
	t.Helper()
	task := *testTask(t)
	task.RAGFirst = true
	server := httptest.NewServer(claude)
	t.Cleanup(server.Close)
	bot, err := New("test-key", &task, Sources{Backend: &fakeBackend{}, RAG: knowledge},
		option.WithBaseURL(server.URL), option.WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	return bot
}

// TestRunRAGFirst: with rag_first the RAG service is asked before Claude, and Claude gets
// its answer (cleaned of citations) with the question.
func TestRunRAGFirst(t *testing.T) {
	claude := &fakeClaude{toolCalls: `{"type": "tool_use", "id": "toolu_1", "name": "search_knowledge", "input": {"query": "What does cardiology cost?"}}`}
	knowledge := &fakeRAG{}
	bot := ragFirstBot(t, claude, knowledge)

	result, err := bot.Run(context.Background(), Request{Question: "What does cardiology cover?", ReplyLanguage: "English"})
	if err != nil {
		t.Fatal(err)
	}
	// Looked up first with the question itself, then by Claude with its own query.
	if len(knowledge.questions) != 2 || knowledge.questions[0] != "What does cardiology cover?" {
		t.Fatalf("rag questions = %q", knowledge.questions)
	}
	prompt := claude.firstPrompt(t)
	if !strings.Contains(prompt, "<knowledge>\nCardiology covers heart checks.\n</knowledge>") ||
		!strings.Contains(prompt, "Question: What does cardiology cover?") {
		t.Fatalf("prompt = %q", prompt)
	}
	if len(result.ToolCalls) != 2 || result.ToolCalls[0].Name != ragFirstTool || !result.ToolCalls[0].OK ||
		result.ToolCalls[0].Source != appconfig.SourceRAG {
		t.Fatalf("tool calls = %+v", result.ToolCalls)
	}
	if result.Intent != IntentKnowledge {
		t.Fatalf("intent = %s", result.Intent)
	}
}

// TestRunRAGFirstDown: a failed lookup is recorded and Claude is told, not left guessing.
func TestRunRAGFirstDown(t *testing.T) {
	claude := &fakeClaude{toolCalls: `{"type": "tool_use", "id": "toolu_1", "name": "fleet_status", "input": {}}`}
	knowledge := &failingRAG{}
	bot := ragFirstBot(t, claude, knowledge)

	result, err := bot.Run(context.Background(), Request{Question: "Anything?", ReplyLanguage: "English"})
	if err != nil {
		t.Fatal(err)
	}
	if knowledge.calls != 1 || !strings.Contains(claude.firstPrompt(t), "could not be searched in advance") {
		t.Fatalf("calls %d, prompt %q", knowledge.calls, claude.firstPrompt(t))
	}
	if first := result.ToolCalls[0]; first.Name != ragFirstTool || first.OK || first.Error == "" {
		t.Fatalf("rag_first call = %+v", first)
	}
}

// Without rag_first the question goes to Claude alone.
func TestRunWithoutRAGFirst(t *testing.T) {
	claude := &fakeClaude{toolCalls: `{"type": "tool_use", "id": "toolu_1", "name": "fleet_status", "input": {}}`}
	knowledge := &fakeRAG{}
	bot := newTestBot(t, claude, Sources{Backend: &fakeBackend{}, RAG: knowledge})
	if _, err := bot.Run(context.Background(), Request{Question: "Free units?", ReplyLanguage: "English"}); err != nil {
		t.Fatal(err)
	}
	if len(knowledge.questions) != 0 || strings.Contains(claude.firstPrompt(t), "<knowledge>") {
		t.Fatal("RAG asked without rag_first")
	}
}

// A scheduler tool runs inside the chatbot with the caller of the question, takes its
// description and schema from the built-in, and counts as an action.
func TestRunSchedulerTool(t *testing.T) {
	claude := &fakeClaude{toolCalls: `{"type": "tool_use", "id": "toolu_1", "name": "schedule_call", "input": {"agent": "irrl"}}`}
	server := httptest.NewServer(claude)
	t.Cleanup(server.Close)

	var gotCaller *Caller
	task := &appconfig.Task{SystemPrompt: "front desk", Tools: []appconfig.Tool{{Name: "schedule_call", Source: appconfig.SourceScheduler}}}
	sources := Sources{Scheduler: map[string]LocalTool{"schedule_call": {
		Description: "Book a call.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"agent":{"type":"string"}},"required":["agent"]}`),
		Action:      true,
		Run: func(ctx context.Context, input json.RawMessage) (string, error) {
			gotCaller = CallerFrom(ctx)
			return `{"booked": true}`, nil
		},
	}}}
	bot, err := New("test-key", task, sources, option.WithBaseURL(server.URL), option.WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	result, err := bot.Run(context.Background(), Request{Question: "call me in a minute", ReplyLanguage: "English",
		Caller: &Caller{WebCallID: 7, Name: "Alice"}})
	if err != nil {
		t.Fatal(err)
	}
	if gotCaller == nil || gotCaller.WebCallID != 7 {
		t.Fatalf("tool ran for caller %+v", gotCaller)
	}
	if result.Intent != IntentAction || result.ToolCalls[0].Source != appconfig.SourceScheduler {
		t.Fatalf("result %+v", result)
	}
	tools := claude.requests[0]["tools"].([]any)
	if def := tools[0].(map[string]any); def["description"] != "Book a call." {
		t.Fatalf("tool definition %v", def)
	}
	if prompt := claude.firstPrompt(t); !strings.Contains(prompt, "You are on a call with Alice.") || !strings.Contains(prompt, " IST.") {
		t.Fatalf("prompt %q", prompt)
	}

	// Without the scheduler (no database) the app cannot be built.
	if _, err := New("k", task, Sources{}); err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("built without the scheduler: %v", err)
	}
}
