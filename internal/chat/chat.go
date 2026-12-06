// Package chat is the AI orchestrator. It answers a question with Claude, which picks the
// app's tools (backend endpoints and RAG lookups) and may call several for one question.
// The system prompt and tools come from the app config, so one Bot serves any app, and it
// knows nothing about HTTP, audio or translation, so every channel can share it.
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/shared/constant"

	"aichatbot/internal/appconfig"
	"aichatbot/internal/rag"
)

const (
	chatModel   = "claude-opus-5-5"
	chatMaxRows = 20
	// maxIterations caps the Claude calls for one question.
	maxIterations = 8
)

// Intents: which kinds of tools answered a question.
const (
	IntentNone      = "none"      // no tool: a direct reply or a clarifying question
	IntentKnowledge = "knowledge" // RAG only
	IntentLiveData  = "live_data" // backend reads only
	IntentCombined  = "combined"  // RAG and backend reads
	IntentAction    = "action"    // at least one backend call that changes something
)

// ist is India Standard Time; a fixed zone avoids depending on tzdata in the container.
var ist = time.FixedZone("IST", 5*60*60+30*60)

// Bot answers natural-language questions for one app. Every figure comes from the app's
// tools, so the backend's own rules apply.
type Bot struct {
	anthropicClient anthropic.Client
	systemPrompt    string
	anthropicTools  []anthropic.BetaTool
	// ragFirst, when set (the task's rag_first), is asked every question before Claude.
	ragFirst KnowledgeSearcher
}

// New builds a Bot from an app's task config; its tools call sources. opts are added to
// the Claude client's options (tests point it at a fake server).
func New(apiKey string, task *appconfig.Task, sources Sources, opts ...option.RequestOption) (*Bot, error) {
	tools, err := buildTools(task.Tools, sources)
	if err != nil {
		return nil, err
	}
	bot := &Bot{
		anthropicClient: anthropic.NewClient(append([]option.RequestOption{option.WithAPIKey(apiKey)}, opts...)...),
		systemPrompt:    task.SystemPrompt,
		anthropicTools:  tools,
	}
	if task.RAGFirst {
		if sources.RAG == nil {
			return nil, errors.New("rag_first needs a RAG service")
		}
		bot.ragFirst = sources.RAG
	}
	return bot, nil
}

// Request is one question for the orchestrator.
type Request struct {
	Question string
	// ReplyLanguage is the language to answer in, e.g. "English".
	ReplyLanguage string
	// History is the conversation so far, oldest first, so a follow-up such as "and last
	// month?" is understood. Empty for a one-off question.
	History []Exchange
	// Caller is who is asking, when known; tools such as booking a call act for them.
	Caller *Caller
}

// Exchange is one earlier question and the answer given.
type Exchange struct {
	Question string
	Answer   string
}

// Result is the orchestrator's answer and how it got there.
type Result struct {
	Answer    string
	ToolCalls []ToolCall
	Intent    string
}

// Run answers one question. The Result is never nil: on error it still lists the tool
// calls made before the failure.
func (b *Bot) Run(ctx context.Context, req Request) (*Result, error) {
	ctx, calls := withCallLog(ctx)
	if req.Caller != nil {
		ctx = WithCaller(ctx, req.Caller)
	}
	answer, err := b.run(ctx, req)
	result := &Result{Answer: answer, ToolCalls: calls.list()}
	result.Intent = intentOf(result.ToolCalls)
	return result, err
}

// Answer runs the tool loop for one question and returns Claude's final reply, written in
// replyLanguage. It makes Bot an agentrunner.AgentRunner.
func (b *Bot) Answer(ctx context.Context, question, replyLanguage string) (string, error) {
	result, err := b.Run(ctx, Request{Question: question, ReplyLanguage: replyLanguage})
	return result.Answer, err
}

func (b *Bot) run(ctx context.Context, req Request) (string, error) {
	now := time.Now().In(ist).Format("Monday, 2006-01-02, 15:04 IST")
	caller := ""
	if req.Caller != nil && req.Caller.Name != "" {
		caller = fmt.Sprintf("You are on a call with %s.\n", req.Caller.Name)
	}
	prompt := fmt.Sprintf("Today is %s.\n%sWrite the answer in %s.\n\n%sQuestion: %s",
		now, caller, req.ReplyLanguage, b.knowledgeFirst(ctx, req.Question), req.Question)

	runner := b.anthropicClient.Beta.Messages.NewToolRunner(b.anthropicTools, anthropic.BetaToolRunnerParams{
		BetaMessageNewParams: anthropic.BetaMessageNewParams{
			Model:        chatModel,
			MaxTokens:    16000,
			System:       []anthropic.BetaTextBlockParam{{Text: b.systemPrompt}},
			OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortMedium},
			Fallbacks:    anthropic.BetaFallbacksParamUnion{OfDefault: constant.ValueOf[constant.Default]()},
			Betas:        []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
			Messages:     conversation(req.History, prompt),
		},
		MaxIterations: maxIterations,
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
	if strings.TrimSpace(answer.String()) == "" {
		if message.StopReason == anthropic.BetaStopReasonToolUse {
			return "", fmt.Errorf("no answer after %d steps", maxIterations)
		}
		return "", fmt.Errorf("no answer")
	}
	return strings.TrimSpace(answer.String()), nil
}

// ragFirstTool names the lookup made before Claude in the tool-call log.
const ragFirstTool = "rag_first"

// knowledgeFirst asks the RAG service the question before Claude does (rag_first) and
// returns the result as a section of the prompt; "" when rag_first is off. A failed lookup
// is noted so Claude can still use its tools. The lookup is logged like a tool call.
func (b *Bot) knowledgeFirst(ctx context.Context, question string) string {
	if b.ragFirst == nil {
		return ""
	}
	start := time.Now()
	result, err := b.ragFirst.Query(ctx, question)
	input, _ := json.Marshal(map[string]string{"query": question})
	call := ToolCall{Name: ragFirstTool, Source: appconfig.SourceRAG, Input: input, OK: err == nil,
		DurationMS: time.Since(start).Milliseconds()}
	if err != nil {
		call.Error = err.Error()
	}
	if calls, _ := ctx.Value(callLogKey{}).(*callLog); calls != nil {
		calls.add(call)
	}
	log.Printf("chat %s duration=%dms err=%v", ragFirstTool, call.DurationMS, err)

	if err != nil {
		return "The knowledge base could not be searched in advance for this question; use your tools if you need it.\n\n"
	}
	return "Knowledge base results for this question (searched in advance):\n<knowledge>\n" +
		rag.CleanAnswer(result.Answer) + "\n</knowledge>\n" +
		"Answer from these results. If they do not answer the question, for example a follow-up that only " +
		"makes sense with the earlier conversation, search again with a standalone question instead of guessing.\n\n"
}

// conversation is the earlier exchanges as alternating user and assistant messages,
// followed by prompt.
func conversation(history []Exchange, prompt string) []anthropic.BetaMessageParam {
	messages := make([]anthropic.BetaMessageParam, 0, 2*len(history)+1)
	for _, ex := range history {
		if strings.TrimSpace(ex.Question) == "" || strings.TrimSpace(ex.Answer) == "" {
			continue // an empty turn would be rejected
		}
		messages = append(messages,
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(ex.Question)),
			anthropic.BetaMessageParam{
				Role:    anthropic.BetaMessageParamRoleAssistant,
				Content: []anthropic.BetaContentBlockParamUnion{anthropic.NewBetaTextBlock(ex.Answer)},
			})
	}
	return append(messages, anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(prompt)))
}

// intentOf names the kinds of tools that were called.
func intentOf(calls []ToolCall) string {
	var knowledge, liveData bool
	for _, call := range calls {
		switch {
		case call.Action:
			return IntentAction
		case call.Source == appconfig.SourceRAG:
			knowledge = true
		default:
			liveData = true
		}
	}
	switch {
	case knowledge && liveData:
		return IntentCombined
	case knowledge:
		return IntentKnowledge
	case liveData:
		return IntentLiveData
	}
	return IntentNone
}
