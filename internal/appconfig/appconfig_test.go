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
		if tool.Method != "GET" {
			t.Errorf("tool %s method = %q, want GET", tool.Name, tool.Method)
		}
	}

	bamboo := cfg.Apps["bamboo"]
	if bamboo == nil || bamboo.RAG == nil || bamboo.Task != nil {
		t.Fatalf("bamboo = %+v, want RAG only", bamboo)
	}
	if bamboo.RAG.BaseURL != "http://rag:9000" || bamboo.RAG.QueryPath != "/api/v1/rag/query" {
		t.Errorf("bamboo rag = %+v", bamboo.RAG)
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
