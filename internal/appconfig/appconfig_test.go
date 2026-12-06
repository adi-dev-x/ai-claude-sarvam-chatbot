package appconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadRepoConfig checks the shipped config/apps.json.
func TestLoadRepoConfig(t *testing.T) {
	t.Setenv("BACKEND_URL", "")
	t.Setenv("BACKEND_API_KEY", "secret")
	t.Setenv("RAG_URL", "http://rag:9000/")

	cfg, err := Load("../../config/apps.json")
	if err != nil {
		t.Fatal(err)
	}

	irrl := cfg.Apps["irrl"]
	if irrl == nil || irrl.Task == nil {
		t.Fatal("irrl has no task")
	}
	if got := len(irrl.Task.Tools); got != 14 {
		t.Errorf("irrl tools = %d, want 14", got)
	}
	if !strings.HasPrefix(irrl.Task.SystemPrompt, "You are the voice assistant") {
		t.Errorf("irrl system prompt not read from file: %.40q", irrl.Task.SystemPrompt)
	}
	b := irrl.Task.Backend
	if b.BaseURL != "http://localhost:5080" || b.APIKey != "secret" || b.PathPrefix != "/irrl/chat-reports/" {
		t.Errorf("irrl backend = %+v", b)
	}
	for _, tool := range irrl.Task.Tools {
		if tool.Source != SourceBackend || tool.Method != "GET" || tool.IsAction() {
			t.Errorf("tool %s = %s %s, want a backend GET", tool.Name, tool.Source, tool.Method)
		}
	}

	bamboo := cfg.Apps["bamboo"]
	if bamboo == nil || bamboo.RAG == nil || bamboo.Task == nil {
		t.Fatalf("bamboo = %+v, want a task and a rag section", bamboo)
	}
	if bamboo.RAG.BaseURL != "http://rag:9000" || bamboo.RAG.QueryPath != "/api/v1/rag/query" {
		t.Errorf("bamboo rag = %+v", bamboo.RAG)
	}
	if bamboo.Task.Backend != nil || len(bamboo.Task.Tools) != 1 {
		t.Fatalf("bamboo task = %+v, want one tool and no backend", bamboo.Task)
	}
	search := bamboo.Task.Tools[0]
	if search.Source != SourceRAG || search.Method != "" || !strings.Contains(string(search.InputSchema), `"query"`) {
		t.Errorf("bamboo tool = %+v, want a rag tool with the default query schema", search)
	}
}

func TestLoadErrors(t *testing.T) {
	t.Setenv("UNSET_KEY", "")
	tool := `{"name": "t", "description": "d", "endpoint": "e"}`
	task := func(tools string) string {
		return `{"apps": {"a": {"task": {"system_prompt": "p", "backend": {"base_url": "http://x"}, "tools": [` + tools + `]}}}}`
	}

	tests := []struct {
		name, config, want string
	}{
		{"no apps", `{"apps": {}}`, "no apps defined"},
		{"unknown field", `{"apps": {"a": {"rag": {"base_url": "http://x", "url": "y"}}}}`, `unknown field "url"`},
		{"bad app name", `{"apps": {"A/b": {"rag": {"base_url": "http://x"}}}}`, "name must be"},
		{"empty app", `{"apps": {"a": {}}}`, "needs a task or a rag section"},
		{"missing key", `{"apps": {"a": {"task": {"system_prompt": "p", "backend": {"base_url": "http://x", "auth_header": "K", "api_key": "${UNSET_KEY}"}, "tools": [` + tool + `]}}}}`, "api_key is empty"},
		{"no prompt", `{"apps": {"a": {"task": {"backend": {"base_url": "http://x"}, "tools": [` + tool + `]}}}}`, "system prompt is empty"},
		{"no tools", task(""), "no tools defined"},
		{"duplicate tool", task(tool + "," + tool), `tool "t" is defined twice`},
		{"bad method", task(`{"name": "t", "description": "d", "endpoint": "e", "method": "TRACE"}`), "method TRACE is not supported"},
		{"bad schema", task(`{"name": "t", "description": "d", "endpoint": "e", "input_schema": {"type": "string"}}`), `"type": "object"`},
		{"bad source", task(`{"name": "t", "description": "d", "source": "sql"}`), `source "sql" is not supported`},
		{"rag tool without rag", task(`{"name": "t", "description": "d", "source": "rag"}`), "app has no rag section"},
		{"rag tool with endpoint", `{"apps": {"a": {"rag": {"base_url": "http://r"}, "task": {"system_prompt": "p", "tools": [{"name": "t", "description": "d", "source": "rag", "endpoint": "e"}]}}}}`, "only for backend tools"},
		{"rag tool without query", `{"apps": {"a": {"rag": {"base_url": "http://r"}, "task": {"system_prompt": "p", "tools": [{"name": "t", "description": "d", "source": "rag", "input_schema": {"type": "object", "properties": {"q": {"type": "string"}}}}]}}}}`, `"query" string property`},
		{"backend tool without backend", `{"apps": {"a": {"rag": {"base_url": "http://r"}, "task": {"system_prompt": "p", "tools": [` + tool + `]}}}}`, "task has no backend section"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "apps.json")
			if err := os.WriteFile(path, []byte(tt.config), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Load error = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestExpandEnv(t *testing.T) {
	t.Setenv("SET_VAR", "value")
	t.Setenv("EMPTY_VAR", "")
	for in, want := range map[string]string{
		"${SET_VAR}":               "value",
		"${SET_VAR:-fallback}":     "value",
		"${EMPTY_VAR:-fallback}":   "fallback",
		"http://${EMPTY_VAR:-h}:1": "http://h:1",
		"plain":                    "plain",
	} {
		if got := expandEnv(in); got != want {
			t.Errorf("expandEnv(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRAGFirstAndGreeting(t *testing.T) {
	dir := t.TempDir()
	write := func(config string) (*Config, error) {
		path := filepath.Join(dir, "apps.json")
		if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	cfg, err := write(`{"apps": {"kb": {
		"greeting": "Hi, this is KB.",
		"task": {"system_prompt": "x", "rag_first": true, "tools": [{"name": "search", "source": "rag", "description": "d"}]},
		"rag": {"base_url": "http://rag.invalid"}}}}`)
	if err != nil {
		t.Fatal(err)
	}
	if app := cfg.Apps["kb"]; !app.Task.RAGFirst || app.Greeting != "Hi, this is KB." {
		t.Fatalf("app = %+v, task = %+v", app, app.Task)
	}
	_, err = write(`{"apps": {"kb": {"task": {"system_prompt": "x", "rag_first": true, "tools": []}}}}`)
	if err == nil || !strings.Contains(err.Error(), "rag_first needs") {
		t.Fatalf("rag_first without rag: %v", err)
	}
}

func TestWebCallAndScheduler(t *testing.T) {
	dir := t.TempDir()
	write := func(config string) (*Config, error) {
		path := filepath.Join(dir, "apps.json")
		if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	t.Setenv("TEST_WC_EMAIL", "kb@example.test")
	t.Setenv("TEST_WC_PASSWORD", "secret1")
	cfg, err := write(`{"apps": {
		"kb": {"description": " Docs. ", "webcall": {"email": "${TEST_WC_EMAIL}", "password": "${TEST_WC_PASSWORD}", "name": "KB", "mode": "rag"},
			"rag": {"base_url": "http://rag.invalid"}},
		"desk": {"webcall": {"email": "${TEST_UNSET_EMAIL}", "password": "${TEST_UNSET_PASSWORD}", "name": "Desk"},
			"task": {"system_prompt": "x", "tools": [{"name": "schedule_call", "source": "scheduler"}]}},
		"named": {"rag": {"base_url": "http://rag.invalid", "agent": "kb-db"}}}}`)
	if err != nil {
		t.Fatal(err)
	}
	kb := cfg.Apps["kb"]
	if kb.WebCall == nil || kb.WebCall.Email != "kb@example.test" || kb.WebCall.Mode != ModeRAG || kb.Description != "Docs." {
		t.Fatalf("kb = %+v %+v", kb, kb.WebCall)
	}
	if kb.RAG.Agent != "kb" || cfg.Apps["named"].RAG.Agent != "kb-db" {
		t.Fatalf("RAG agents %q, %q", kb.RAG.Agent, cfg.Apps["named"].RAG.Agent)
	}
	desk := cfg.Apps["desk"]
	if desk.WebCall != nil {
		t.Fatal("an account with no email or password is not off")
	}
	if !desk.Task.UsesScheduler() || kb.Task != nil {
		t.Fatal("UsesScheduler")
	}

	for config, want := range map[string]string{
		`{"apps": {"a": {"webcall": {"email": "e", "password": "", "name": "A"}, "task": {"system_prompt": "x", "tools": [{"name": "s", "source": "scheduler"}]}}}}`:                 "set both email and password",
		`{"apps": {"a": {"webcall": {"email": "e", "password": "p", "name": "A", "mode": "rag"}, "task": {"system_prompt": "x", "tools": [{"name": "s", "source": "scheduler"}]}}}}`: `mode "rag" needs`,
		`{"apps": {"a": {"webcall": {"email": "e", "password": "p", "name": "A"}, "rag": {"base_url": "http://x"}}}}`:                                                                `mode "chat" needs`,
		`{"apps": {"a": {"webcall": {"email": "e", "password": "p"}, "rag": {"base_url": "http://x"}}}}`:                                                                             "name is empty",
		`{"apps": {"a": {"task": {"system_prompt": "x", "tools": [{"name": "s", "source": "scheduler", "endpoint": "e"}]}}}}`:                                                        "only for backend tools",
	} {
		if _, err := write(config); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", config, err, want)
		}
	}
}
