// Package appconfig loads the applications the chatbot answers for from a JSON file.
//
// Each application is selected by the {app} segment of the request path and says where its
// questions go: a task backend whose endpoints Claude calls as tools (transcribetask), a RAG
// service that answers from documents (transcriberag), or both. Adding an application or a
// tool is a change to the file, not to the code.
package appconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const defaultRAGQueryPath = "/api/v1/rag/query"

type Config struct {
	Apps map[string]*App `json:"apps"`
}

// App is one application. At least one of Task and RAG is set.
type App struct {
	Task *Task `json:"task,omitempty"`
	RAG  *RAG  `json:"rag,omitempty"`
}

// Task answers questions with Claude, which calls the backend's endpoints as tools.
type Task struct {
	// SystemPrompt is the prompt text; SystemPromptFile is a file holding it, relative to
	// the config file. Exactly one is set.
	SystemPrompt     string  `json:"system_prompt,omitempty"`
	SystemPromptFile string  `json:"system_prompt_file,omitempty"`
	Backend          Backend `json:"backend"`
	Tools            []Tool  `json:"tools"`
}

// Backend is the service a task's tools call. BaseURL and APIKey may reference environment
// variables as ${NAME} or ${NAME:-default}.
type Backend struct {
	BaseURL string `json:"base_url"`
	// PathPrefix is put between BaseURL and each tool's endpoint.
	PathPrefix string `json:"path_prefix,omitempty"`
	// AuthHeader, when set, is sent with APIKey on every request.
	AuthHeader string `json:"auth_header,omitempty"`
	APIKey     string `json:"api_key,omitempty"`
	// DataField, when set, is the field of the JSON response holding the result; the rest of
	// the envelope is dropped. Empty passes the whole response to Claude.
	DataField string `json:"data_field,omitempty"`
	// HealthEndpoint is a cheap GET endpoint used by the health check. Empty skips the check.
	HealthEndpoint string `json:"health_endpoint,omitempty"`
}

// Tool exposes one backend endpoint to Claude.
type Tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Method is GET (the default) or DELETE, which send the input as query parameters,
	// or POST, PUT or PATCH, which send it as a JSON body.
	Method   string `json:"method,omitempty"`
	Endpoint string `json:"endpoint"`
	// InputSchema is the JSON schema of the tool input, an object. Empty means no input.
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// RAG answers questions from a RAG service. BaseURL may reference environment variables.
type RAG struct {
	BaseURL   string `json:"base_url"`
	QueryPath string `json:"query_path,omitempty"`
}

var (
	// appNamePattern keeps app names safe to use as a path segment.
	appNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	// toolNamePattern is what the Claude API accepts as a tool name.
	toolNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
)

// Load reads and validates the config file at path, filling in defaults, expanding
// environment variables and reading system prompt files.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("app config: %w", err)
	}

	var cfg Config
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("app config %s: %w", path, err)
	}
	if len(cfg.Apps) == 0 {
		return nil, fmt.Errorf("app config %s: no apps defined", path)
	}

	dir := filepath.Dir(path)
	for name, app := range cfg.Apps {
		if err := app.resolve(name, dir); err != nil {
			return nil, fmt.Errorf("app config %s: app %q: %w", path, name, err)
		}
	}
	return &cfg, nil
}

func (a *App) resolve(name, dir string) error {
	if !appNamePattern.MatchString(name) {
		return errors.New("name must be lowercase letters, digits, '-' or '_'")
	}
	if a == nil || (a.Task == nil && a.RAG == nil) {
		return errors.New("needs a task or a rag section")
	}
	if a.Task != nil {
		if err := a.Task.resolve(dir); err != nil {
			return fmt.Errorf("task: %w", err)
		}
	}
	if a.RAG != nil {
		if err := a.RAG.resolve(); err != nil {
			return fmt.Errorf("rag: %w", err)
		}
	}
	return nil
}

func (t *Task) resolve(dir string) error {
	switch {
	case t.SystemPrompt != "" && t.SystemPromptFile != "":
		return errors.New("set system_prompt or system_prompt_file, not both")
	case t.SystemPromptFile != "":
		file := t.SystemPromptFile
		if !filepath.IsAbs(file) {
			file = filepath.Join(dir, file)
		}
		prompt, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("system_prompt_file: %w", err)
		}
		t.SystemPrompt = string(prompt)
	}
	t.SystemPrompt = strings.TrimSpace(t.SystemPrompt)
	if t.SystemPrompt == "" {
		return errors.New("system prompt is empty")
	}

	if err := t.Backend.resolve(); err != nil {
		return fmt.Errorf("backend: %w", err)
	}

	if len(t.Tools) == 0 {
		return errors.New("no tools defined")
	}
	seen := make(map[string]bool, len(t.Tools))
	for i := range t.Tools {
		tool := &t.Tools[i]
		if err := tool.resolve(); err != nil {
			return fmt.Errorf("tool %d (%q): %w", i, tool.Name, err)
		}
		if seen[tool.Name] {
			return fmt.Errorf("tool %q is defined twice", tool.Name)
		}
		seen[tool.Name] = true
	}
	return nil
}

func (b *Backend) resolve() error {
	b.BaseURL = strings.TrimRight(expandEnv(b.BaseURL), "/")
	if b.BaseURL == "" {
		return errors.New("base_url is empty")
	}
	// Normalised to "/" or "/a/b/" so endpoints can be appended directly.
	if prefix := strings.Trim(b.PathPrefix, "/"); prefix == "" {
		b.PathPrefix = "/"
	} else {
		b.PathPrefix = "/" + prefix + "/"
	}
	b.APIKey = expandEnv(b.APIKey)
	if b.AuthHeader != "" && b.APIKey == "" {
		return fmt.Errorf("auth_header %s is set but api_key is empty (check the environment variable it names)", b.AuthHeader)
	}
	return nil
}

func (t *Tool) resolve() error {
	if !toolNamePattern.MatchString(t.Name) {
		return errors.New("name must be 1-64 letters, digits, '-' or '_'")
	}
	if strings.TrimSpace(t.Description) == "" {
		return errors.New("description is empty")
	}
	if strings.TrimSpace(t.Endpoint) == "" {
		return errors.New("endpoint is empty")
	}

	t.Method = strings.ToUpper(t.Method)
	switch t.Method {
	case "":
		t.Method = http.MethodGet
	case http.MethodGet, http.MethodDelete, http.MethodPost, http.MethodPut, http.MethodPatch:
	default:
		return fmt.Errorf("method %s is not supported", t.Method)
	}

	if len(bytes.TrimSpace(t.InputSchema)) == 0 {
		t.InputSchema = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	var schema struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
		return fmt.Errorf("input_schema: %w", err)
	}
	if schema.Type != "object" {
		return errors.New(`input_schema must have "type": "object"`)
	}
	return nil
}

func (r *RAG) resolve() error {
	r.BaseURL = strings.TrimRight(expandEnv(r.BaseURL), "/")
	if r.BaseURL == "" {
		return errors.New("base_url is empty")
	}
	if r.QueryPath == "" {
		r.QueryPath = defaultRAGQueryPath
	}
	return nil
}

// expandEnv replaces ${NAME} and $NAME with the environment variable, and ${NAME:-default}
// with the default when the variable is unset or empty.
func expandEnv(s string) string {
	return os.Expand(s, func(name string) string {
		name, fallback, _ := strings.Cut(name, ":-")
		if value := os.Getenv(name); value != "" {
			return value
		}
		return fallback
	})
}
