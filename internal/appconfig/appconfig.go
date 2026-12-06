// Package appconfig loads the applications the chatbot answers for from a JSON file.
//
// Each application is selected by the {app} segment of the request path. Its task section
// gives Claude a system prompt and tools (used by chat and transcribetask); each tool calls
// the app's backend, its RAG service or the call scheduler. Its rag section is that RAG
// service, which transcriberag also queries directly. Its webcall section is the WebCall
// account it takes and places calls with. Adding an application or a tool is a change to
// the file, not to the code.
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

// Tool sources: where a tool's calls go.
const (
	SourceBackend = "backend"
	SourceRAG     = "rag"
	// SourceScheduler tools are built in: they book calls from other agents (see package
	// schedule). Their description and input schema default to the built-in ones.
	SourceScheduler = "scheduler"
)

// WebCall modes: how an agent answers on its calls.
const (
	ModeChat = "chat" // the app's assistant: Claude and its tools
	ModeRAG  = "rag"  // straight from the app's RAG service
)

// defaultRAGSchema is the input of a rag tool that does not define its own.
const defaultRAGSchema = `{"type":"object","properties":{"query":{"type":"string","description":"The question to look up, in English"}},"required":["query"],"additionalProperties":false}`

type Config struct {
	Apps map[string]*App `json:"apps"`
}

// App is one application. At least one of Task and RAG is set.
type App struct {
	Task *Task `json:"task,omitempty"`
	RAG  *RAG  `json:"rag,omitempty"`
	// Greeting, when set, is what the assistant says when a call to this app connects,
	// instead of the global WEBRTC_GREETING / WEBCALL_GREETING.
	Greeting string `json:"greeting,omitempty"`
	// Description says what this agent handles; the central agent reads it to book a
	// call with the right one.
	Description string `json:"description,omitempty"`
	// WebCall, when set, puts this agent on the WebCall server (WEBCALL_URL) with its own
	// account: it answers calls to it and places the calls booked with it.
	WebCall *WebCall `json:"webcall,omitempty"`
}

// WebCall is an agent's WebCall account. Email and Password may reference environment
// variables as ${NAME}; when both come out empty the account is off (App.WebCall nil), so
// one apps.json serves setups with and without WebCall.
type WebCall struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	// Name is what callers see; used when the account is registered on first start.
	Name string `json:"name"`
	// Mode is "chat" (the default) or "rag".
	Mode string `json:"mode,omitempty"`
}

// Task answers questions with Claude, which picks and calls the tools.
type Task struct {
	// SystemPrompt is the prompt text; SystemPromptFile is a file holding it, relative to
	// the config file. Exactly one is set.
	SystemPrompt     string `json:"system_prompt,omitempty"`
	SystemPromptFile string `json:"system_prompt_file,omitempty"`
	// Backend is required when a tool has source "backend".
	Backend *Backend `json:"backend,omitempty"`
	Tools   []Tool   `json:"tools"`
	// RAGFirst sends every question to the app's RAG service before Claude sees it, and
	// gives Claude the result with the question. Claude still has its tools, e.g. to look
	// up a follow-up as a standalone question. Needs the app's rag section.
	RAGFirst bool `json:"rag_first,omitempty"`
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

// Tool is one thing Claude can call: a backend endpoint or a RAG lookup.
type Tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Source is "backend" (the default), "rag" or "scheduler".
	Source string `json:"source,omitempty"`
	// Method and Endpoint are for backend tools. Method is GET (the default) or DELETE,
	// which send the input as query parameters, or POST, PUT or PATCH, which send it as a
	// JSON body and count as actions.
	Method   string `json:"method,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	// InputSchema is the JSON schema of the tool input, an object; inputs are checked
	// against it before the tool runs. Empty means no input for a backend tool, and
	// {"query": string} for a rag tool, whose schema must have a "query" string.
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// RAG answers questions from a RAG service. BaseURL may reference environment variables.
type RAG struct {
	BaseURL   string `json:"base_url"`
	QueryPath string `json:"query_path,omitempty"`
	// Agent is sent with every query as "agent", so the RAG service answers from this
	// agent's database. Defaults to the app's name.
	Agent string `json:"agent,omitempty"`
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
		if err := a.Task.resolve(dir, a.RAG != nil); err != nil {
			return fmt.Errorf("task: %w", err)
		}
	}
	if a.RAG != nil {
		if err := a.RAG.resolve(name); err != nil {
			return fmt.Errorf("rag: %w", err)
		}
	}
	if a.WebCall != nil {
		a.WebCall.Email, a.WebCall.Password = strings.TrimSpace(expandEnv(a.WebCall.Email)), expandEnv(a.WebCall.Password)
		if a.WebCall.Email == "" && a.WebCall.Password == "" {
			a.WebCall = nil
		} else if err := a.WebCall.resolve(a); err != nil {
			return fmt.Errorf("webcall: %w", err)
		}
	}
	a.Description = strings.TrimSpace(a.Description)
	return nil
}

func (w *WebCall) resolve(app *App) error {
	if w.Email == "" || w.Password == "" {
		return errors.New("set both email and password (check the environment variables they name)")
	}
	if w.Name = strings.TrimSpace(w.Name); w.Name == "" {
		return errors.New("name is empty")
	}
	switch w.Mode {
	case "", ModeChat:
		w.Mode = ModeChat
		if app.Task == nil {
			return errors.New(`mode "chat" needs the app's task section`)
		}
	case ModeRAG:
		if app.RAG == nil {
			return errors.New(`mode "rag" needs the app's rag section`)
		}
	default:
		return fmt.Errorf("mode %q is not supported (use %q or %q)", w.Mode, ModeChat, ModeRAG)
	}
	return nil
}

func (t *Task) resolve(dir string, hasRAG bool) error {
	if t.RAGFirst && !hasRAG {
		return errors.New("rag_first needs the app's rag section")
	}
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

	if t.Backend != nil {
		if err := t.Backend.resolve(); err != nil {
			return fmt.Errorf("backend: %w", err)
		}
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
		if tool.Source == SourceBackend && t.Backend == nil {
			return fmt.Errorf("tool %q calls the backend but the task has no backend section", tool.Name)
		}
		if tool.Source == SourceRAG && !hasRAG {
			return fmt.Errorf("tool %q calls the RAG service but the app has no rag section", tool.Name)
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
	if t.Source == SourceScheduler {
		// Built in: package chat checks the name and fills in what is left out.
		if t.Method != "" || t.Endpoint != "" {
			return errors.New("method and endpoint are only for backend tools")
		}
		return nil
	}
	if strings.TrimSpace(t.Description) == "" {
		return errors.New("description is empty")
	}
	switch t.Source {
	case "", SourceBackend:
		t.Source = SourceBackend
		if err := t.resolveBackend(); err != nil {
			return err
		}
	case SourceRAG:
		if t.Method != "" || t.Endpoint != "" {
			return errors.New("method and endpoint are only for backend tools")
		}
		if len(bytes.TrimSpace(t.InputSchema)) == 0 {
			t.InputSchema = json.RawMessage(defaultRAGSchema)
		}
	default:
		return fmt.Errorf("source %q is not supported (use %q, %q or %q)", t.Source, SourceBackend, SourceRAG, SourceScheduler)
	}

	var schema struct {
		Type       string `json:"type"`
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
		return fmt.Errorf("input_schema: %w", err)
	}
	if schema.Type != "object" {
		return errors.New(`input_schema must have "type": "object"`)
	}
	if t.Source == SourceRAG && schema.Properties["query"].Type != "string" {
		return errors.New(`input_schema of a rag tool must have a "query" string property`)
	}
	return nil
}

func (t *Tool) resolveBackend() error {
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
	return nil
}

// UsesScheduler reports whether the task has scheduler tools, which need a database.
func (t *Task) UsesScheduler() bool {
	for _, tool := range t.Tools {
		if tool.Source == SourceScheduler {
			return true
		}
	}
	return false
}

// IsAction reports whether the tool changes something: a backend call other than GET.
func (t *Tool) IsAction() bool {
	return t.Source == SourceBackend && t.Method != http.MethodGet
}

func (r *RAG) resolve(app string) error {
	r.BaseURL = strings.TrimRight(expandEnv(r.BaseURL), "/")
	if r.BaseURL == "" {
		return errors.New("base_url is empty")
	}
	if r.Agent = strings.TrimSpace(expandEnv(r.Agent)); r.Agent == "" {
		r.Agent = app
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
