package goagent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/shared/constant"
)

const (
	chatModel        = "claude-opus-5-5"
	chatMaxRows      = 20
	chatSystemPrompt = `You are the voice assistant for the owner of a scaffolding and equipment rental business.
The owner asks about performance, income, customers, payments, equipment and returns.

How the data works:
- Rental income is earned per day: each rented unit earns its daily rent for every day it is out, up to its planned end date. A period's income comes from business_snapshot or income_by_equipment for that period.
- Paid on an order = advance + completed invoices. Owed = order amount minus paid.
- Invoices have no payment date and no due date, so "overdue payment" means money still owed on an order older than N days (use receivables with min_age_days, 30 if not specified).
- The only recorded cost is repair cost. "Profit" can only mean rental income minus repair cost; say so when you use it.
- Not recorded at all: general business expenses (salaries, fuel, rent), cash or bank balance, equipment purchase price, maintenance schedules. For questions that need these, say plainly that this information is not recorded, and offer what the data can tell instead.

How to answer:
- Use tools for every number; never guess. Compare periods by calling a tool once per period.
- For forecasts or advice (next month's revenue, pricing, what to buy or replace), base it on the trends and utilization the tools return and say it is an estimate.
- Questions may be in Malayalam, Hindi, English or another Indian language. Write the answer in the language the request names, in its own script, keeping customer names, order numbers and product codes as they appear in the data.
- Amounts are Indian rupees: write ₹ with Indian digit grouping (₹1,25,000).
- While reading name of (item) tool, don't spell alphabets, instead say the names of the tools also say the description of tools but don't read product code.
- The answer is converted to speech, so it is read aloud: plain sentences, no markdown, lists, tables or emoji. Give the direct answer first. Keep simple questions to one or two sentences; broad questions such as "how is my business doing" or "what needs my attention" may use up to five short sentences covering the most important points.`
)

var ist = time.FixedZone("IST", 5*60*60+30*60)

type ClaudeAgents struct {
	APIKey string
	Client anthropic.Client
	Tools  []anthropic.BetaTool

	loggedIn bool
}

func (cl *ClaudeAgents) Initialiser(apiKey string) {
	cl.Client = anthropic.NewClient(option.WithAPIKey(apiKey))
	cl.loggedIn = true
}

// Login creates the Claude client from APIKey.
func (cl *ClaudeAgents) Login() {
	cl.Initialiser(cl.APIKey)
}

func (cl *ClaudeAgents) Check() {
	log.Printf("claude agent logged in: %t", cl.loggedIn)
}

func (cl *ClaudeAgents) Logout() {
	cl.Client = anthropic.Client{}
	cl.loggedIn = false
}

func (cl *ClaudeAgents) BuildTools() {

}
func (cl *ClaudeAgents) Answer(ctx context.Context, question, replyLanguage string) (string, error) {
	if !cl.loggedIn {
		return "", errors.New("claude agent is not logged in")
	}
	today := time.Now().In(ist).Format("Monday, 2006-01-02")
	prompt := fmt.Sprintf("Today is %s.\nWrite the answer in %s.\n\nQuestion: %s", today, replyLanguage, question)

	runner := cl.Client.Beta.Messages.NewToolRunner(cl.Tools, anthropic.BetaToolRunnerParams{
		BetaMessageNewParams: anthropic.BetaMessageNewParams{
			Model:        chatModel,
			MaxTokens:    16000,
			System:       []anthropic.BetaTextBlockParam{{Text: chatSystemPrompt}},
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
