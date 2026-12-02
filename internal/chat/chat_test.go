package chat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"aichatbot/internal/appconfig"
	"aichatbot/internal/backend"
)

// TestToolsFromConfig builds the irrl tools from config/apps.json and runs one against a
// fake rental app, checking the schema Claude sees and the request the tool sends.
func TestToolsFromConfig(t *testing.T) {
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
	bot, err := New("unused", task, backend.NewClient("irrl", task.Backend))
	if err != nil {
		t.Fatal(err)
	}
	if len(bot.anthropicTools) != len(task.Tools) {
		t.Fatalf("built %d tools, want %d", len(bot.anthropicTools), len(task.Tools))
	}

	var snapshot = bot.anthropicTools[0]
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

	result, err := snapshot.Execute(context.Background(), json.RawMessage(`{"from": "2026-11-01", "to": "2026-11-30"}`))
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/irrl/chat-reports/snapshot" || gotQuery != "from=2026-11-01&to=2026-11-30" || gotKey != "secret" {
		t.Errorf("request = %s?%s key=%q", gotPath, gotQuery, gotKey)
	}
	if len(result) != 1 || result[0].OfText == nil || result[0].OfText.Text != `{"rental_income": 1000}` {
		t.Errorf("result = %+v", result)
	}
}

func TestTruncateRows(t *testing.T) {
	if got := truncateRows(nil); got != "(no content)" {
		t.Errorf("empty = %q", got)
	}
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
