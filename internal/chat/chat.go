// Package chat answers questions with Claude, calling an app's backend endpoints as tools.
// The system prompt and the tools come from the app config, so one Bot serves any app.
package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/shared/constant"
	"github.com/anthropics/anthropic-sdk-go/toolrunner"

	"aichatbot/internal/appconfig"
	"aichatbot/internal/backend"
)

const (
	chatModel   = "claude-opus-5-5"
	chatMaxRows = 20
)

// ist is India Standard Time; a fixed zone avoids depending on tzdata in the container.
var ist = time.FixedZone("IST", 5*60*60+30*60)

// Bot answers natural-language questions for one app. Its tools are the app's backend
// endpoints, so every figure follows the backend's own rules.
type Bot struct {
	anthropicClient anthropic.Client
	backend         *backend.Client
	systemPrompt    string
	anthropicTools  []anthropic.BetaTool
}

// New builds a Bot from an app's task config; its tools call backendClient.
func New(apiKey string, task *appconfig.Task, backendClient *backend.Client) (*Bot, error) {
	bot := &Bot{
		anthropicClient: anthropic.NewClient(option.WithAPIKey(apiKey)),
		backend:         backendClient,
		systemPrompt:    task.SystemPrompt,
	}
	tools, err := bot.buildTools(task.Tools)
	if err != nil {
		return nil, err
	}
	bot.anthropicTools = tools
	return bot, nil
}

// Answer runs the tool loop for one question and returns Claude's final reply,
// written in replyLanguage (e.g. "Malayalam").
func (b *Bot) Answer(ctx context.Context, question, replyLanguage string) (string, error) {
	today := time.Now().In(ist).Format("Monday, 2006-01-02")
	prompt := fmt.Sprintf("Today is %s.\nWrite the answer in %s.\n\nQuestion: %s", today, replyLanguage, question)

	runner := b.anthropicClient.Beta.Messages.NewToolRunner(b.anthropicTools, anthropic.BetaToolRunnerParams{
		BetaMessageNewParams: anthropic.BetaMessageNewParams{
			Model:        chatModel,
			MaxTokens:    16000,
			System:       []anthropic.BetaTextBlockParam{{Text: b.systemPrompt}},
			OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortMedium},
			Fallbacks:    anthropic.BetaFallbacksParamUnion{OfDefault: constant.ValueOf[constant.Default]()},
			Betas:        []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
			Messages: []anthropic.BetaMessageParam{
				anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(prompt)),
			},
		},
		MaxIterations: 8,
	})

	message, err := runner.RunToCompletion(ctx)
	if err != nil {
		return "", fmt.Errorf("chat failed: %w", err)
	}
	if message.StopReason == anthropic.BetaStopReasonRefusal {
		return "", fmt.Errorf("the question was declined")
	}

	var answer strings.Builder
	for _, block := range message.Content {
		if text, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			answer.WriteString(text.Text)
		}
	}
	return strings.TrimSpace(answer.String()), nil
}

// buildTools turns the configured tool definitions into tools that call the backend.
func (b *Bot) buildTools(defs []appconfig.Tool) ([]anthropic.BetaTool, error) {
	tools := make([]anthropic.BetaTool, 0, len(defs))
	for _, def := range defs {
		tool, err := toolrunner.NewBetaToolFromBytes(def.Name, def.Description, def.InputSchema, b.callEndpoint(def))
		if err != nil {
			return nil, fmt.Errorf("failed to build chat tool %s: %w", def.Name, err)
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

// callEndpoint returns the handler for one tool: it sends Claude's input to the tool's endpoint.
func (b *Bot) callEndpoint(def appconfig.Tool) func(context.Context, json.RawMessage) (anthropic.BetaToolResultBlockParamContentUnion, error) {
	return func(ctx context.Context, input json.RawMessage) (anthropic.BetaToolResultBlockParamContentUnion, error) {
		data, err := b.backend.Call(ctx, def.Method, def.Endpoint, input)
		log.Printf("chat tool %s input=%s err=%v", def.Name, input, err)
		if err != nil {
			return anthropic.BetaToolResultBlockParamContentUnion{}, err
		}
		return anthropic.BetaToolResultBlockParamContentUnion{
			OfText: &anthropic.BetaTextBlockParam{Text: truncateRows(data)},
		}, nil
	}
}

// truncateRows keeps at most chatMaxRows rows of a JSON array, noting how many there were.
func truncateRows(data json.RawMessage) string {
	if len(bytes.TrimSpace(data)) == 0 {
		// The API rejects empty text blocks; an endpoint may answer with no body.
		return "(no content)"
	}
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
