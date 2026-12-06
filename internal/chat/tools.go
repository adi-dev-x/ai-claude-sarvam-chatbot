package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/toolrunner"

	"aichatbot/internal/appconfig"
	"aichatbot/internal/rag"
)

// BackendCaller calls an app's backend endpoints; *backend.Client implements it.
type BackendCaller interface {
	Call(ctx context.Context, method, endpoint string, input json.RawMessage) (json.RawMessage, error)
}

// KnowledgeSearcher answers a question from an app's documents; *rag.Client implements it.
type KnowledgeSearcher interface {
	Query(ctx context.Context, question string) (*rag.Response, error)
}

// Sources are the services an app's tools call. A source is nil when the app has none;
// config loading guarantees no tool needs a missing source.
type Sources struct {
	Backend BackendCaller
	RAG     KnowledgeSearcher
	// Scheduler holds the built-in tools of source "scheduler", by name.
	Scheduler map[string]LocalTool
}

// LocalTool is a tool that runs inside the chatbot, such as booking a call.
type LocalTool struct {
	Description string
	InputSchema json.RawMessage
	// Action marks a tool that changes something.
	Action bool
	Run    func(ctx context.Context, input json.RawMessage) (string, error)
}

// Caller is who is asking, when the channel knows it (a WebCall call).
type Caller struct {
	// WebCallID is the caller's WebCall user id; 0 when not on WebCall.
	WebCallID int64
	Name      string
}

type callerKey struct{}

// WithCaller returns ctx carrying caller, for tools that act on the caller's behalf.
func WithCaller(ctx context.Context, caller *Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

// CallerFrom returns the caller in ctx, or nil when the channel does not know who it is.
func CallerFrom(ctx context.Context) *Caller {
	caller, _ := ctx.Value(callerKey{}).(*Caller)
	return caller
}

// ToolCall records one tool call made while answering a question.
type ToolCall struct {
	Name   string `json:"name"`
	Source string `json:"source"` // "backend", "rag" or "scheduler"
	// Action is true for calls that change something: backend calls other than GET, and
	// booking or cancelling a call.
	Action     bool            `json:"action,omitempty"`
	Input      json.RawMessage `json:"input,omitempty"`
	OK         bool            `json:"ok"`
	Error      string          `json:"error,omitempty"`
	DurationMS int64           `json:"duration_ms"`
}

// errInvalidInput marks a tool input that does not match the tool's schema.
var errInvalidInput = errors.New("invalid tool input")

// callLog collects the tool calls of one question. Tools run in parallel, hence mu.
type callLog struct {
	mu    sync.Mutex
	calls []ToolCall
}

type callLogKey struct{}

func withCallLog(ctx context.Context) (context.Context, *callLog) {
	calls := &callLog{}
	return context.WithValue(ctx, callLogKey{}, calls), calls
}

func (l *callLog) add(call ToolCall) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, call)
}

func (l *callLog) list() []ToolCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]ToolCall(nil), l.calls...)
}

// buildTools turns the app's tool definitions into tools Claude can call. Each one checks
// its input against its schema, then calls the backend or the RAG service.
func buildTools(defs []appconfig.Tool, sources Sources) ([]anthropic.BetaTool, error) {
	tools := make([]anthropic.BetaTool, 0, len(defs))
	for _, def := range defs {
		action := def.IsAction()
		if def.Source == appconfig.SourceScheduler {
			local, ok := sources.Scheduler[def.Name]
			if !ok {
				return nil, fmt.Errorf("tool %s: no such scheduler tool (scheduling needs DATABASE_URL)", def.Name)
			}
			if strings.TrimSpace(def.Description) == "" {
				def.Description = local.Description
			}
			if len(def.InputSchema) == 0 {
				def.InputSchema = local.InputSchema
			}
			action = local.Action
		}
		inputSchema, err := parseSchema(def.InputSchema)
		if err != nil {
			return nil, fmt.Errorf("tool %s: input_schema: %w", def.Name, err)
		}
		run, err := executor(def, sources)
		if err != nil {
			return nil, fmt.Errorf("tool %s: %w", def.Name, err)
		}
		tool, err := toolrunner.NewBetaToolFromBytes(def.Name, def.Description, def.InputSchema,
			recordedTool(def, action, inputSchema, run))
		if err != nil {
			return nil, fmt.Errorf("failed to build chat tool %s: %w", def.Name, err)
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

// runFunc runs one validated tool call and returns the text Claude reads.
type runFunc func(ctx context.Context, input json.RawMessage) (string, error)

// executor returns the function that runs def against its source.
func executor(def appconfig.Tool, sources Sources) (runFunc, error) {
	switch def.Source {
	case appconfig.SourceBackend:
		if sources.Backend == nil {
			return nil, errors.New("calls the backend but the app has none")
		}
		return func(ctx context.Context, input json.RawMessage) (string, error) {
			data, err := sources.Backend.Call(ctx, def.Method, def.Endpoint, input)
			if err != nil {
				return "", err
			}
			return truncateRows(data), nil
		}, nil

	case appconfig.SourceRAG:
		if sources.RAG == nil {
			return nil, errors.New("calls the RAG service but the app has none")
		}
		return func(ctx context.Context, input json.RawMessage) (string, error) {
			var in struct {
				Query string `json:"query"`
			}
			if err := json.Unmarshal(input, &in); err != nil || strings.TrimSpace(in.Query) == "" {
				return "", fmt.Errorf("%w: query is empty", errInvalidInput)
			}
			result, err := sources.RAG.Query(ctx, in.Query)
			if err != nil {
				return "", err
			}
			return rag.CleanAnswer(result.Answer), nil
		}, nil

	case appconfig.SourceScheduler:
		return sources.Scheduler[def.Name].Run, nil // checked in buildTools
	}
	return nil, fmt.Errorf("source %q is not supported", def.Source)
}

// recordedTool wraps run with the input check and records the call in the context's callLog.
func recordedTool(def appconfig.Tool, action bool, inputSchema *schema, run runFunc) func(context.Context, json.RawMessage) (anthropic.BetaToolResultBlockParamContentUnion, error) {
	return func(ctx context.Context, input json.RawMessage) (anthropic.BetaToolResultBlockParamContentUnion, error) {
		start := time.Now()
		var text string
		err := inputSchema.validate(input)
		if err != nil {
			err = fmt.Errorf("%w: %v", errInvalidInput, err)
		} else {
			text, err = run(ctx, input)
		}

		call := ToolCall{
			Name:       def.Name,
			Source:     def.Source,
			Action:     action,
			Input:      append(json.RawMessage(nil), input...),
			OK:         err == nil,
			DurationMS: time.Since(start).Milliseconds(),
		}
		if err != nil {
			call.Error = err.Error()
		}
		if calls, _ := ctx.Value(callLogKey{}).(*callLog); calls != nil {
			calls.add(call)
		}
		// Inputs can hold names or phone numbers, so only the outcome is logged.
		log.Printf("chat tool %s source=%s duration=%dms err=%v", def.Name, def.Source, call.DurationMS, err)

		if err != nil {
			return anthropic.BetaToolResultBlockParamContentUnion{}, err
		}
		if strings.TrimSpace(text) == "" {
			// The API rejects empty text blocks; an endpoint may answer with no body.
			text = "(no content)"
		}
		return anthropic.BetaToolResultBlockParamContentUnion{
			OfText: &anthropic.BetaTextBlockParam{Text: text},
		}, nil
	}
}

// truncateRows keeps at most chatMaxRows rows of a JSON array, noting how many there were.
func truncateRows(data json.RawMessage) string {
	var rows []json.RawMessage
	if json.Unmarshal(data, &rows) != nil || len(rows) <= chatMaxRows {
		return string(data)
	}
	out, err := json.Marshal(map[string]any{
		"rows":       rows[:chatMaxRows],
		"total_rows": len(rows),
		"note":       fmt.Sprintf("only the first %d rows are shown", chatMaxRows),
	})
	if err != nil {
		return string(data)
	}
	return string(out)
}
