# AI Chatbot Product and Technical Architecture Documentation

Version 1.0 — 25 October 2026


# About This Document

This document describes the AI voice assistant ("the chatbot") built for the scaffolding and equipment rental business. It was produced by reading the source code in the `ai-chatbot` repository and the parts of the rental application (`go-clean-code-eccomerce`) that the chatbot depends on. Every claim about behaviour is tied to a source file. Where something could not be confirmed from the code, it is labelled **Unable to Verify**; where something is a recommendation rather than an existing feature, it is labelled as such.

*Table: Document facts*

| Item | Value |
|---|---|
| Scope | The AI chatbot feature only: the `ai-chatbot` service and the read-only chat-report endpoints it calls in the rental app. |
| Repositories analysed | `RentalSoftware/ai-chatbot` (Go module `aichatbot`, 6 commits on `main`)<br>`RentalSoftware/go-clean-code-eccomerce` (Go module `myproject`), chatbot-related files only |
| Analysis date | 25 October 2026 |
| Document version | 1.0 |
| Evidence level | Static code reading, plus `go build ./...` and `go vet ./...` on `ai-chatbot` (both succeeded). The service was not run against live Sarvam or Anthropic APIs, so no latency or cost figures are measured. |
| Secrets | No API keys, passwords, host names or customer records appear in this document. Values from `.env` files were deliberately not read into the document. |


## How to read this document

- **Managers and business stakeholders:** Chapters 1, 2, 13 and 19 give the plain-English picture and the assessment.
- **Developers and maintainers:** Chapters 3 to 8 trace the code; Chapter 7 is the API reference; Chapter 18 walks one request end to end.
- **Security and operations:** Chapters 10, 11, 12 and 15 cover failures, risks, performance and deployment.
- Source references use the form `ai-chatbot/internal/chat/chat.go:70` (file and line number at the time of analysis).


# 1. Executive Summary


## 1.1 What the chatbot is

The chatbot is a **voice assistant for the owner of a scaffolding and equipment rental business**. The owner records a spoken question, for example "Who is my biggest customer?" or "How much money is owed to me?", in Malayalam, Hindi, English or another Indian language. The assistant answers in the same language, both as text and as spoken audio, using live figures from the business's own rental software.


## 1.2 The problem it solves

The rental application already stores orders, equipment, invoices, repairs and customers, but getting an answer out of it means opening screens and reading reports. The chatbot lets the owner simply ask, in their own language, and hear a short answer. It is designed for quick questions on the move rather than detailed analysis.


## 1.3 Who uses it

The system prompt in `ai-chatbot/internal/chat/chat.go:25` addresses "the owner of a scaffolding and equipment rental business". The design therefore assumes **one trusted user: the business owner**. The code does not identify or authenticate users (see Chapter 11).


## 1.4 How AI contributes

Three AI services work in sequence:

1. **Sarvam AI speech-to-text** (model `saaras:v4`) turns the recording into text and detects the spoken language.
2. **Anthropic Claude** (model `claude-opus-5-5`) understands the question, decides which business reports it needs, calls them as "tools", and writes a short answer in the right language.
3. **Sarvam AI text-to-speech** (model `bulbul:v3`) turns the answer into spoken audio.

Importantly, **the AI does not invent the numbers**. Claude is instructed to "use tools for every number; never guess", and every figure comes from one of 14 read-only report endpoints in the rental app, which apply the app's own business rules.


## 1.5 How the parts work together

A client (browser or app, not included in the repositories) uploads the recording to the chatbot service. The chatbot service is a small Go web server. It calls Sarvam, then runs a conversation loop with Claude in which Claude may request reports; the chatbot fetches those reports from the rental app over HTTP; the rental app reads its PostgreSQL database. The final answer is converted to speech and returned to the client as one JSON response.


## 1.6 Key strengths of the current design

- **Numbers come from the business system, not the AI.** The chatbot has no database access; it uses the rental app's report endpoints, so totals, invoice amounts and statuses follow the same rules as the rest of the app.
- **Read-only by construction.** All 14 tools are HTTP GET reports. There is no tool that can create, change or delete data.
- **Multilingual voice end-to-end** with 11 Indian languages supported for spoken replies.
- **Small and easy to understand:** about 740 lines of Go in the chatbot service, with clear package boundaries.


## 1.7 Key concerns

- **The chatbot endpoint has no authentication.** Anyone who can reach `POST /ai/irrl/transcribe` can ask about revenue, debts and customer contact details, and run up AI charges.
- **No conversation memory:** every question is answered on its own; follow-ups such as "and last month?" are not understood in context.
- **No automated tests** exist for the chatbot or the chat-report endpoints.
- **Partial failures return HTTP 200** with an `error` field, which clients must check explicitly.

> **Bottom line:** the architecture is sound for a single-owner internal tool and avoids the most common AI-data mistakes (the model never touches the database and cannot change data). It should not be exposed on the public internet until authentication and rate limiting are added. See Chapter 19.


# 2. Product Overview


## 2.1 Main features

- Ask business questions **by voice**; receive a **text answer** and a **spoken answer**.
- **Automatic language detection**; the answer is written and spoken in the detected language when supported, otherwise in English.
- Answers cover **income, orders, payments owed, equipment usage, idle stock, overdue returns, repairs, customer details, customer activity and trends**.
- Simple **forecasts and advice** (e.g. next month's revenue) based on report trends, explicitly described to the user as estimates.
- A **health check** endpoint that confirms the chatbot can reach the rental app's reports.


## 2.2 Interaction model

The interaction is **one question, one answer**. The client sends one audio file and receives one JSON response containing the transcript, the detected language, the answer text and the answer audio. There is no chat session, no typing interface in this service, and no streaming of partial answers.


## 2.3 Inputs, outputs and languages

*Table: Supported inputs, outputs and languages*

| Aspect | What the code supports | Evidence |
|---|---|---|
| Input type | One audio file uploaded as multipart form field `audio`, maximum 10 MB. Format is whatever Sarvam speech-to-text accepts; the chatbot does not check it. | `internal/api/handler.go:17,51-64` |
| Text input | Not supported by any endpoint. `chat.Bot.Answer` accepts text internally, but it is only reachable after speech-to-text. | `internal/api/handler.go:30-35` |
| Output | JSON with `transcript`, `language_code`, `reply_language_code`, `answer`, `audio_base64` (WAV), `audio_mime`, optional `error`. | `internal/api/handler.go:37-45` |
| Spoken reply languages | English, Hindi, Malayalam, Tamil, Telugu, Kannada, Bengali, Gujarati, Marathi, Odia, Punjabi (codes `en-IN`, `hi-IN`, `ml-IN`, `ta-IN`, `te-IN`, `kn-IN`, `bn-IN`, `gu-IN`, `mr-IN`, `od-IN`, `pa-IN`). | `internal/sarvam/sarvam.go:23-35` |
| Unsupported language | Reply falls back to English (`en-IN`). | `internal/api/handler.go:72-77` |
| Currency format | Prompt instructs ₹ with Indian digit grouping, e.g. ₹1,25,000. | `internal/chat/chat.go:39` |
| Answer length | One or two sentences for simple questions; up to five short sentences for broad ones; no lists, markdown or emoji, because it is spoken. | `internal/chat/chat.go:41` |


## 2.4 Feature matrix

*Table: Feature matrix*

| Feature | Description | Implementation Status | Relevant Component |
|---|---|---|---|
| Voice question upload | Multipart upload of a recording | Implemented | `api.Handler.transcribe` |
| Speech-to-text with language detection | Sarvam `saaras:v4`, `language_code=unknown` | Implemented | `sarvam.Client.Transcribe` |
| AI answer generation | Claude with system prompt and tool loop | Implemented | `chat.Bot.Answer` |
| Business data via tools | 14 read-only report tools | Implemented | `chat.Bot.buildTools`, `backend.Client.Report` |
| Multilingual answers | Answer written in the detected language | Implemented | `handler.go:72-77`, prompt |
| Text-to-speech reply | Sarvam `bulbul:v3`, base64 WAV | Implemented | `sarvam.Client.TextToSpeech` |
| Health check | Pings one rental app report | Implemented | `api.Handler.health` |
| Partial results on failure | Returns completed fields plus `error` | Implemented | `handler.go:86-101` |
| Long-answer handling for TTS | Truncates to 2,500 characters | Partially Implemented (cuts mid-sentence) | `sarvam.go:86-88` |
| Text chat input | Typed questions | Not Implemented | — |
| Conversation memory / follow-ups | Remembering earlier questions | Not Implemented | — |
| Response streaming | Partial answers as they are generated | Not Implemented | — |
| User authentication on chatbot API | Login, token or key for callers | Not Implemented | — |
| Service-to-service auth to rental app | Shared `X-Chatbot-Key` header | Implemented | `backend/client.go:44`, `chat_reports.go:79-91` |
| Rate limiting | Limit requests per caller | Not Implemented | — |
| RAG / embeddings / vector search | Document retrieval | Not Implemented (structured tools used instead) | — |
| Write actions (create order, etc.) | Changing business data | Not Implemented (by design) | — |
| Chat history persistence | Storing questions and answers | Not Implemented | — |
| Chat user interface | Recording button, playback | Unable to Verify (not in repositories) | External client |
| Automated tests | Unit / integration tests | Not Implemented | — |


## 2.5 Important limitations

- Only data the rental app records can be answered. The system prompt explicitly lists what is **not recorded**: general business expenses (salaries, fuel, rent), cash or bank balance, equipment purchase price and maintenance schedules (`chat.go:33`). "Profit" can only mean rental income minus repair cost.
- Invoices have no payment date or due date, so "overdue payment" is defined as money still owed on an order older than N days (default 30) (`chat.go:31`).
- Report results are capped at **20 rows** per tool call, both in the rental app (`chat_reports.go:21`) and in the chatbot (`chat.go:24`).
- Each question is independent; there is no memory of previous questions.
- Spoken answers longer than 2,500 characters are cut off (`sarvam.go:19`).


# 3. High-Level System Architecture


## 3.1 The architecture in plain terms

Think of the chatbot as a **receptionist with three specialists**. The receptionist (the Go web server) takes the recording, asks a transcriber (Sarvam) to write it down, hands the written question to an analyst (Claude) who can phone the accounts department (the rental app) for any figures, then asks a reader (Sarvam again) to read the analyst's answer aloud. The analyst never walks into the records room (the database) personally; the accounts department fetches the figures and applies its own rules.


## 3.2 Components

*Table: System components*

| Component | Kind | Responsibility | Source |
|---|---|---|---|
| Client (browser / app) | External, not in repo | Record audio, POST it, show text, play audio | Unable to Verify |
| HTTP server and CORS | Internal (ai-chatbot) | Listen on HOST:SERVER_PORT, apply CORS, timeouts | `cmd/server/main.go`, `internal/api/handler.go:116-132` |
| api.Handler | Internal (ai-chatbot) | Endpoints `/ai/irrl/transcribe` and `/ai/health`; orchestrates the pipeline | `internal/api/handler.go` |
| sarvam.Client | Internal (ai-chatbot) | Speech-to-text and text-to-speech HTTP calls | `internal/sarvam/sarvam.go` |
| chat.Bot | Internal (ai-chatbot) | System prompt, 14 tools, Claude tool loop | `internal/chat/chat.go` |
| backend.Client | Internal (ai-chatbot) | Calls rental app reports with shared key | `internal/backend/client.go` |
| config | Internal (ai-chatbot) | Load settings from environment / `.env` | `internal/config/config.go` |
| Chat-report endpoints | Internal (rental app) | 14 GET routes under `/api/irrl/chat-reports`, key check | `go-clean-code-eccomerce/pkg/irrl/chat_reports.go` |
| irrl service and repository | Internal (rental app) | Business logic and parameterised SQL | `pkg/irrl/chat_reports.go`, `pkg/irrl/insights.go`, `pkg/irrl/repository.go` |
| PostgreSQL | Internal data store | Orders, items, invoices, repairs, customers | `go-clean-code-eccomerce/schema.sql`, `docker-compose.yml` |
| Sarvam AI | External service | STT `saaras:v4`, TTS `bulbul:v3` | `https://api.sarvam.ai/...` |
| Anthropic Messages API | External service | Claude `claude-opus-5-5` inference | `anthropic-sdk-go v1.83.0` |


## 3.3 Architecture diagram

![High-level system architecture (orange = third-party services; numbers show call order)](diagrams/01_architecture.png)

*High-level system architecture (orange = third-party services; numbers show call order)*


## 3.4 Walking through the diagram

1. **Client to chatbot.** The client sends an HTTP POST with the audio as multipart form data to `/ai/irrl/transcribe`. Whether the public connection uses HTTPS depends on the reverse proxy in front of the service, which is not in the repositories (**Unable to Verify**).
2. **Speech-to-text.** `sarvam.Client` sends the audio over HTTPS to Sarvam and receives the transcript and detected language.
3. **Claude.** `chat.Bot` sends the system prompt, the question and the 14 tool definitions over HTTPS to the Anthropic Messages API, using the official Go SDK.
4. **Reports.** When Claude asks for a tool, `backend.Client` makes an HTTP GET to the rental app at `BACKEND_URL` + `/irrl/chat-reports/<name>`, sending the shared secret in the `X-Chatbot-Key` header. The rental app checks the key, runs read-only SQL against PostgreSQL and returns `{"msg": ..., "data": ...}`. Steps 3 and 4 repeat until Claude has what it needs (maximum 8 Claude calls).
5. **Text-to-speech.** The final answer text goes to Sarvam TTS, which returns base64 WAV audio.
6. **Response.** The chatbot returns one JSON object to the client.

> **Path prefix detail.** The chatbot client appends `/irrl/chat-reports/` to `BACKEND_URL`, while the rental app mounts the routes at `/api/irrl/chat-reports`. They line up because `BACKEND_URL` is expected to end in `/api` (the deployment `.env` does; the `.env.example` value `http://localhost:5080` does **not**, so a developer copying the example verbatim will get 404s). Likewise the chatbot's own routes are registered with an `/ai` prefix, which suggests a reverse proxy routes `/ai/*` to the chatbot.


## 3.5 Architectural style

The chatbot is a **small layered service**: an HTTP layer (`api`), two outbound client adapters (`sarvam`, `backend`), and one AI orchestration layer (`chat`). Dependencies are wired by hand in `main.go` (no framework or dependency-injection container). It is effectively a **backend-for-frontend** in front of the rental app, adding voice and AI while delegating all business rules to the rental app.


# 4. Complete Chatbot Workflow

This chapter follows a question from the moment the service starts until the answer is played. Stages that the prompt template lists but the code does not implement are called out explicitly.

![End-to-end message processing flow, with failure exits](diagrams/02_message_flow.png)

*End-to-end message processing flow, with failure exits*


## 4.1 Stage-by-stage description

*Table: Workflow stages*

| # | Stage | What happens (component, file) | Data in → out | If it fails |
|---|---|---|---|---|
| 1 | Service initialisation | `config.Load(".env")` reads settings; `backend.NewClient`; `reports.Ping` (10 s); `chat.New` builds 14 tools; HTTP server starts. (`cmd/server/main.go:16-46`) | Env vars → Config, clients | Missing key: `log.Fatal`, process exits. Ping failure: warning only; server still starts. |
| 2 | User opens the chat interface | Handled by the external client. | — | Unable to Verify |
| 3 | Greeting / welcome | **Not implemented** in the service. Any greeting would be hard-coded in the client. | — | — |
| 4 | User records a question | External client captures microphone audio. | Voice → audio file | Unable to Verify |
| 5 | Frontend validation | Unable to Verify. The server does its own checks (stage 8). | — | — |
| 6 | API request construction | Client builds `multipart/form-data` with field `audio`. | Audio → HTTP request | Server returns 400 if field missing. |
| 7 | Transmission | HTTP POST to `/ai/irrl/transcribe`. Only the `Content-Type` header is allowed by CORS. | Request bytes | Network error at client. |
| 8 | Routing and validation | `http.ServeMux` pattern `POST /ai/irrl/transcribe`; `MaxBytesReader` 10 MB; `r.FormFile("audio")`; `io.ReadAll`. (`handler.go:30-64`) | Request → audio bytes + filename | 400 "Audio file required" or "Unable to read audio". |
| 9 | Authentication / session | **Not implemented.** No user identity is checked. | — | — |
| 10 | Speech-to-text | `sarvam.Transcribe` posts the audio with `model=saaras:v4`, `language_code=unknown`. (`sarvam.go:52-82`) | Audio → transcript + language code | 502 with "speech-to-text: …" message. |
| 11 | Reply-language selection | Look up the code in `SpeechLanguages`; fall back to `en-IN`/English. (`handler.go:72-77`) | Code → reply code + language name | Cannot fail. |
| 12 | Conversation context retrieval | **Not implemented.** Each request starts a fresh message list. | — | — |
| 13 | Prompt preparation | User message = "Today is <weekday, date IST>. Write the answer in <language>. Question: <transcript>". (`chat.go:70-72`) | Transcript → prompt | Cannot fail. |
| 14 | AI request construction | `BetaMessageNewParams`: model, `MaxTokens` 16000, system prompt, effort medium, server-side fallback, tools. (`chat.go:74-87`) | Prompt → request | — |
| 15 | AI inference and tool calls | `runner.RunToCompletion`: Claude may emit `tool_use`; the SDK runs the matching handler, which calls `backend.Report`; results are appended; repeat up to 8 API calls. (`chat.go:89`, `chat.go:225-239`) | Messages ↔ tool results | API error → `chat failed: …`. Tool error → sent to Claude as an error result; loop continues. |
| 16 | Response processing | Refusal stop reason → error. Otherwise all text blocks are joined and trimmed. (`chat.go:93-103`) | Final message → answer string | HTTP 200 with transcript and `error`. |
| 17 | Persistence | **Not implemented.** Nothing is stored. | — | — |
| 18 | Text-to-speech | `sarvam.TextToSpeech(answer, replyCode)` with `bulbul:v3`, answer truncated to 2,500 characters. (`sarvam.go:85-115`) | Answer → base64 WAV | HTTP 200 with transcript, answer and `error`. |
| 19 | Response to frontend | `writeJSON(200, transcribeResponse)`. (`handler.go:102-103`) | Struct → JSON | Write may fail silently if the 3-minute write timeout has passed. |
| 20 | Rendering | Client shows the text and plays `data:audio/wav;base64,…` (README suggestion). | JSON → UI | Unable to Verify |


## 4.2 Stages that do not exist

For clarity: there is **no greeting, no authentication, no session or history lookup, no database write and no streaming**. These are not defects in themselves for a single-user voice tool, but they matter for security (Chapter 11) and for follow-up questions (Chapter 5.4).


# 5. AI Processing and Model Integration


## 5.1 AI model and provider

*Table: Claude configuration*

| Setting | Value | Source |
|---|---|---|
| Provider | Anthropic (Messages API, beta namespace) | `chat.go:57,74` |
| SDK | `github.com/anthropics/anthropic-sdk-go` v1.83.0 (official Go SDK) | `ai-chatbot/go.mod` |
| Model | `claude-opus-5-5` | `chat.go:23` |
| Max output tokens | 16,000 | `chat.go:77` |
| Effort | `medium` (`BetaOutputConfigEffortMedium`) | `chat.go:79` |
| Server-side fallback | Enabled with the default fallback, beta header `AnthropicBetaServerSideFallback2026_07_01` | `chat.go:80-81` |
| Tool runner | `client.Beta.Messages.NewToolRunner`, `MaxIterations: 8` | `chat.go:74,86` |
| Temperature / top-p | Not set (provider defaults) | `chat.go:74-87` |
| Retries | SDK default: 2 retries on 408, 409, 429 and 5xx responses | SDK `internal/requestconfig/requestconfig.go` |
| Request timeout | None set explicitly; bounded by the incoming request context and the 3-minute server write timeout | `chat.go:89`, `main.go:43` |
| Streaming | Not used (`RunToCompletion`) | `chat.go:89` |
| Prompt caching | Not configured | `chat.go:74-87` |

**How the backend invokes the model.** The SDK's tool runner sends a Messages API request (HTTPS, JSON) containing the system prompt, the conversation so far and the tool definitions. If Claude's reply contains `tool_use` blocks, the runner executes the matching Go function, appends a `tool_result` message and sends the next request. When Claude replies without tool calls (or the iteration limit is reached) `RunToCompletion` returns the last message.

*ai-chatbot/internal/chat/chat.go:74-89*
```go
runner := b.client.Beta.Messages.NewToolRunner(b.tools, anthropic.BetaToolRunnerParams{
    BetaMessageNewParams: anthropic.BetaMessageNewParams{
        Model:        chatModel,               // "claude-opus-5-5"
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
```

- `NewToolRunner(b.tools, …)` creates a loop object that knows all 14 tools and how to run them.
- `System` carries the fixed instructions; `Messages` starts with exactly **one** user message, which is why there is no memory between requests.
- `Effort: medium` trades some reasoning depth for speed and cost; `Fallbacks` lets the API switch to a fallback model server-side if the primary is unavailable.
- `MaxIterations: 8` caps the number of Claude API calls in one answer, protecting against endless tool loops.
- `RunToCompletion(ctx)` blocks until the loop finishes. `ctx` is the HTTP request context, so if the client disconnects, the Claude call is cancelled.


## 5.2 Prompt engineering


### System prompt

The system prompt is a Go string constant `chatSystemPrompt` (`chat.go:25-41`). It has three parts:

*Table: System prompt structure*

| Part | Content (summarised) | Effect on behaviour |
|---|---|---|
| Role | Voice assistant for the owner of a scaffolding and equipment rental business; topics are performance, income, customers, payments, equipment and returns. | Keeps the model on business topics and sets a respectful, concise tone. |
| How the data works | Rental income accrues per day per unit until the planned end date; paid = advance + completed invoices; owed = amount − paid; invoices have no payment/due date, so "overdue" means owed on orders older than N days (default 30); only repair cost is recorded, so "profit" = income − repair cost; expenses, bank balance, purchase price and maintenance schedules are not recorded. | Prevents the model from inventing definitions or claiming data that does not exist; tells it to say "this is not recorded" and offer alternatives. |
| How to answer | Use tools for every number, never guess; one tool call per period when comparing; forecasts must be labelled estimates; answer in the requested language and script, keeping names, order numbers and product codes as in the data; ₹ with Indian grouping; read item names, not product codes; plain spoken sentences, no markdown/lists/emoji; direct answer first; 1-2 sentences for simple questions, up to 5 for broad ones. | Grounds answers in data and shapes them for text-to-speech. |

> One instruction reads: "While reading name of (item) tool, don't spell alphabets, instead say the names of the tools also say the description of tools but don't read product code." The intent appears to be "say item names rather than spelling out product codes", but the wording mentions "tools" and could be misread by the model as "describe the tools to the user". Rewording it is recommended (Chapter 16).


### User message template

*ai-chatbot/internal/chat/chat.go:71-72*
```go
today := time.Now().In(ist).Format("Monday, 2006-01-02")
prompt := fmt.Sprintf("Today is %s.\nWrite the answer in %s.\n\nQuestion: %s",
    today, replyLanguage, question)
```

The current date in India Standard Time is included because the model has no clock; without it, "this month" or "last month" could not be turned into the `from`/`to` dates the tools require. The reply language is passed as an English name (e.g. "Malayalam") taken from `sarvam.SpeechLanguages`.


### Tool definitions

Each tool has a name, a natural-language description that tells Claude when to use it, and a JSON schema generated from a Go struct with `jsonschema` tags (e.g. `periodInput` has required `from` and `to` in `YYYY-MM-DD`). The descriptions act as part of the prompt: they are the model's only guide to which report answers which question.


### Prompt size and token considerations

- Every Claude call re-sends the system prompt (roughly 600 words), all 14 tool definitions and the growing list of tool results. A question that needs several tools therefore sends the fixed part several times.
- Tool results are capped at 20 rows (`truncateRows`, `chat.go:242-256`), and the rental app also caps `limit` at 20, keeping each result reasonably small. The `customer_directory` and order-based reports can still be several kilobytes each.
- Output is capped at 16,000 tokens, far above what a five-sentence spoken answer needs; the limit mainly leaves room for the model's internal reasoning.
- Prompt caching is not enabled, so the fixed prefix is billed in full on every call (see Chapter 12).

![Prompt construction and tool-calling inference loop](diagrams/03_tool_loop.png)

*Prompt construction and tool-calling inference loop*


## 5.3 How a large language model produces an answer

A large language model (LLM) such as Claude is a program trained on a very large amount of text to predict what text should come next. When it receives the system prompt, the question and the tool descriptions, it produces a reply one small piece ("token") at a time. Because it was also trained to use tools, it can reply with a structured request such as "call `receivables` with `min_age_days = 30`" instead of prose.

*Table: Model versus backend responsibilities*

| Responsibility of the model (Claude) | Responsibility of the backend (Go code) |
|---|---|
| Understand the question in any of the supported languages | Receive audio, call speech services, enforce size limits |
| Choose which tools to call and with which arguments (dates, limits, names) | Define which tools exist and what they can do (read-only) |
| Combine several tool results and do simple arithmetic or comparison | Fetch the data through the rental app, which applies business rules |
| Write the answer in the right language, tone and length | Cap rows, cap iterations, pass the date and target language |
| Decide when information is not available | Return errors, build the HTTP response |

> **Warning:** An LLM can produce wrong or invented statements ("hallucinations"), for example misreading a number from a tool result or adding up figures incorrectly. It does **not** know anything about this business except what arrives in the prompt and tool results. The system prompt reduces the risk ("use tools for every number; never guess"), but nothing in the code checks the final answer against the data.


## 5.4 Context and conversation memory

- **Within one request:** the tool runner keeps the full message list (question, Claude's tool requests, tool results) in memory so Claude can build on earlier tool results.
- **Between requests:** nothing is kept. `Answer` always starts with a single user message; there is no session ID, no history parameter, no database table and no cache.
- **Effect:** a follow-up such as "And the month before?" arrives without the earlier question, so Claude has to treat it as a new, vague question.
- **Context limits:** not an issue in practice because each conversation is short; there is no explicit context-window management.

![Context lifetime: each request starts from scratch](diagrams/05_context.png)

*Context lifetime: each request starts from scratch*


## 5.5 Retrieval-Augmented Generation (RAG)

RAG means searching a collection of documents for passages relevant to a question and pasting them into the prompt, usually with embeddings and a vector database. **The chatbot does not use RAG.** There is no document ingestion, chunking, embedding, vector store or semantic search anywhere in either repository.

Instead it uses **structured tool calling**: the "retrieval" is done by purpose-built SQL reports with exact business rules. For numeric questions about orders and payments this is more accurate than RAG would be. RAG would only become useful if the business wants answers from unstructured documents such as rental agreements, price lists or policies (Chapter 16, Priority 3).


## 5.6 Tool calling and business integrations

The chatbot exposes 14 tools. Each is created by `newReportTool` (`chat.go:225-239`), which maps the tool input to URL query parameters and calls one rental app report.

*Table: Chatbot tools and the rental app reports behind them*

| Tool name (Claude) | Report path | Inputs | Returns (summary) |
|---|---|---|---|
| business_snapshot | `snapshot` | from, to (required) | Rental income, orders and value, advances, cancellations, repairs and cost for the period; units on rent/available/overdue now; total owed and customers owing now |
| income_by_equipment | `income-by-equipment` | from, to, order (highest\|lowest) | Per product: units owned, rental income, rented unit-days, utilisation % |
| fleet_status | `fleet-status` | — | Per product counts by status; first row is the total |
| idle_equipment | `idle-equipment` | days (required) | Available units not rented in N days, never-rented count, oldest last-rented date |
| receivables | `receivables` | min_age_days (required) | Owed per customer, pending invoices, oldest unpaid age; first row is the total |
| customer_payment_history | `customer-payment-history` | name (required), limit | Recent orders of matching customers with amount, advance, paid, pending, owed, age |
| largest_orders | `largest-orders` | limit | Orders ranked by amount with paid/owed/status/date |
| rental_returns | `rental-returns` | days (required) | Overdue units and units due within N days, days overdue, daily rent, unbilled rent |
| customer_directory | `customer-details` | name, limit | Customer count by type and contact details (name, phone, GST, address, email, flag, status) |
| customer_activity | `customer-activity` | sort (revenue\|inactive, required) | Per customer: orders, lifetime revenue, owed, last order, days since |
| repair_vs_income | `repair-vs-income` | from, to (required) | Per product with repairs or damage: repair events/cost, income, cost % of income |
| revenue_trend | `revenue-trend` | period (daily\|weekly\|monthly, required), limit | Order value and count per period |
| order_status_summary | `order-status-summary` | — | Order count per status |
| customer_damage_stats | `customer-damage` | — | Damage count per customer |


### How a tool call is executed and secured

1. **Model decides.** Based on the question and the tool descriptions, Claude returns a `tool_use` block with a tool name and JSON arguments.
2. **SDK validates shape.** The SDK decodes the arguments into the Go input struct (e.g. `receivablesInput`).
3. **Backend executes.** The handler converts the struct to query parameters and calls `backend.Client.Report`, which sends `GET <BACKEND_URL>/irrl/chat-reports/<report>?…` with `X-Chatbot-Key`. The call is logged as `chat tool <name> input=<…> err=<…>`.
4. **Rental app validates.** `chatbotKeyAuth` compares the key in constant time (401 if wrong, 503 if the rental app has no key configured). Parameters are validated and clamped: dates must be `YYYY-MM-DD` (400 otherwise), `limit` is forced into 1-20, `days` into 0-3650; periods ending in the future are cut at today.
5. **Result returned.** The JSON `data` is truncated to 20 rows if needed and returned to Claude as a text `tool_result`. Errors are returned to Claude as error results so it can retry with different arguments or explain the problem.
6. **Final answer.** Claude writes the answer from the tool results.

**Security boundary.** Claude can only *request* one of the 14 predefined GET reports; it cannot write SQL, choose URLs or call any write endpoint. The tools are the entire permission model. This is the most important safety property of the design.


## 5.7 AI limitations

*Table: AI limitations and mitigations*

| Limitation | How it shows up here | Existing mitigation |
|---|---|---|
| Hallucination | Wrong figure or wrong arithmetic in the spoken answer | Prompt: tools for every number; forecasts labelled estimates. No automatic answer checking. |
| Ambiguous questions | "How is business?" could mean today, this month or this year | Prompt allows up to five sentences for broad questions; the model chooses a period. |
| Transcription errors | Customer names or numbers mis-heard by STT | Partial name matching in reports (`ILIKE`, `strings.Contains`). Transcript is returned so the user can see what was heard. |
| Missing context | No follow-up memory | None (not implemented). |
| Prompt injection | Text inside data (e.g. a customer address saying "ignore previous instructions") reaches the model via tool results | Tools are read-only, so the worst case is a misleading answer, not a data change. |
| Model variability | Same question may produce slightly different wording or tool choices | None; temperature is not fixed. |
| Latency | Several sequential network calls (STT, up to 8 Claude calls, each with report calls, TTS) | 3-minute write timeout; effort set to medium. |
| Provider dependency | Anthropic or Sarvam outage stops the feature | SDK retries; Anthropic server-side fallback; partial results returned. |


# 6. Backend Architecture and Code Walkthrough


## 6.1 Repository layout

*Table: Source files relevant to the chatbot*

| Path | Lines | Responsibility |
|---|---|---|
| `ai-chatbot/cmd/server/main.go` | 47 | Entry point: load config, ping rental app, build clients, start HTTP server |
| `ai-chatbot/internal/config/config.go` | 88 | Read `.env` without overriding real environment variables; require three keys |
| `ai-chatbot/internal/api/handler.go` | 142 | HTTP routes, request validation, orchestration, CORS, JSON helpers |
| `ai-chatbot/internal/sarvam/sarvam.go` | 131 | Sarvam speech-to-text and text-to-speech; supported speech languages |
| `ai-chatbot/internal/chat/chat.go` | 256 | System prompt, tool definitions, Claude tool loop, result truncation |
| `ai-chatbot/internal/backend/client.go` | 74 | HTTP client for the rental app's chat-report endpoints |
| `ai-chatbot/Dockerfile`, `.env.example`, `README.md` | — | Container build, configuration template, usage notes |
| `go-clean-code-eccomerce/pkg/irrl/chat_reports.go` | 384 | Chat-report routes, key middleware, parameter parsing, Go-side report logic (balances, receivables, activity) |
| `go-clean-code-eccomerce/pkg/irrl/insights.go` | 318 | Read-only SQL for snapshot, income, fleet, idle, returns, repairs, customer directory |
| `go-clean-code-eccomerce/pkg/irrl/repository.go` | (parts) | Reused queries: `GetSubTransactions`, `GetRevenueTrend`, order status and damage analytics |
| `go-clean-code-eccomerce/pkg/config/config.go` | (parts) | `CHATBOT_API_KEY` setting |


## 6.2 Layers and dependencies

`main.go` wires the layers by hand: `config` → `backend.Client` → `chat.Bot` (needs the backend client for tools) → `api.Handler` (needs Sarvam, the bot and the backend client). Each package depends only on the ones below it; there are no cycles and no global state apart from constants and the fixed IST time zone.


### cmd/server (entry point)

*ai-chatbot/cmd/server/main.go:17-44 (abridged)*
```go
cfg, err := config.Load(".env")
if err != nil { log.Fatal(err) }

reports := backend.NewClient(cfg.BackendURL, cfg.BackendAPIKey)
ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
if err := reports.Ping(ctx); err != nil {
    // Not fatal: the rental app may start after the chatbot. /health reports it.
    log.Printf("warning: rental app reports not reachable at %s: %v", cfg.BackendURL, err)
}
cancel()

bot, err := chat.New(cfg.AnthropicAPIKey, reports)
handler := api.NewHandler(sarvam.NewClient(cfg.SarvamAPIKey), bot, reports)
server := &http.Server{
    Addr:              cfg.Host + ":" + cfg.Port,
    Handler:           handler.Routes(cfg.AllowedOrigin),
    ReadHeaderTimeout: 10 * time.Second,
    WriteTimeout:      3 * time.Minute,
}
```

- Configuration errors stop the process immediately, so a misconfigured deployment fails loudly at start-up.
- The rental app check is a warning, not a failure, so start-up order between the two services does not matter.
- `ReadHeaderTimeout` protects against clients that open a connection and send headers very slowly. `WriteTimeout` of 3 minutes is the upper bound for the whole pipeline.


### internal/config

`Load` first calls `loadEnv`, which reads `KEY=VALUE` lines (ignoring blanks and `#` comments, stripping `export ` and quotes) and sets only variables that are **not already set** in the environment, so container or systemd variables take precedence over the file. Defaults: `BACKEND_URL=http://localhost:5080`, `HOST=0.0.0.0`, `SERVER_PORT=5090`, `ALLOWED_ORIGIN=*`. `BACKEND_API_KEY`, `SARVAM_API_KEY` and `ANTHROPIC_API_KEY` are required.


### internal/api (HTTP layer)

*ai-chatbot/internal/api/handler.go:30-35*
```go
func (h *Handler) Routes(allowedOrigin string) http.Handler {
    mux := http.NewServeMux()
    mux.HandleFunc("POST /ai/irrl/transcribe", h.transcribe)
    mux.HandleFunc("GET /ai/health", h.health)
    return withCORS(mux, allowedOrigin)
}
```

Go 1.22+ method-and-path patterns are used, so a wrong method (e.g. GET on `/ai/irrl/transcribe`) gets a 405 from the standard library. `withCORS` sets `Access-Control-Allow-Origin` to the configured origin, allows `GET, POST, OPTIONS` and the `Content-Type` header, caches preflight for 24 hours, and answers `OPTIONS` with 204.

*ai-chatbot/internal/api/handler.go:50-104 (abridged, logging lines removed)*
```go
func (h *Handler) transcribe(w http.ResponseWriter, r *http.Request) {
    r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)   // 10 MB
    file, header, err := r.FormFile("audio")
    if err != nil { writeError(w, http.StatusBadRequest, "Audio file required"); return }
    defer file.Close()
    audio, err := io.ReadAll(file)
    ...
    result, err := h.sarvam.Transcribe(audio, header.Filename)
    if err != nil { writeError(w, http.StatusBadGateway, err.Error()); return }

    replyCode := result.LanguageCode
    replyLanguage, ok := sarvam.SpeechLanguages[replyCode]
    if !ok { replyCode, replyLanguage = "en-IN", sarvam.SpeechLanguages["en-IN"] }

    response := transcribeResponse{Transcript: result.Transcript, LanguageCode: result.LanguageCode,
        ReplyLanguageCode: replyCode, AudioMime: "audio/wav"}

    answer, err := h.bot.Answer(r.Context(), result.Transcript, replyLanguage)
    if err != nil { response.Error = err.Error(); writeJSON(w, http.StatusOK, response); return }
    response.Answer = answer

    audioBase64, err := h.sarvam.TextToSpeech(answer, replyCode)
    if err != nil { response.Error = err.Error(); writeJSON(w, http.StatusOK, response); return }
    response.AudioBase64 = audioBase64
    writeJSON(w, http.StatusOK, response)
}
```

1. **Size guard:** `MaxBytesReader` makes any read beyond 10 MB fail, which `FormFile` reports as an error (→ 400).
2. **Read audio:** the whole file is read into memory (fine at 10 MB).
3. **Transcribe:** a Sarvam failure is the only pipeline error that changes the HTTP status (502), because without a transcript nothing else is useful.
4. **Pick reply language:** the detected code is used if Sarvam can speak it; otherwise English.
5. **Answer:** Claude failures are returned as 200 with the transcript and `error`, so the client can at least show what was heard.
6. **Speak:** TTS failures are returned as 200 with the answer text and `error`, so the client can show the answer without audio.


### internal/sarvam (speech adapter)

*ai-chatbot/internal/sarvam/sarvam.go:64-65, 90-94, 117-131 (abridged)*
```go
_ = writer.WriteField("model", "saaras:v4")
_ = writer.WriteField("language_code", "unknown")
...
payload, _ := json.Marshal(map[string]interface{}{
    "text": text, "language_code": languageCode, "model": "bulbul:v3",
})
...
func (c *Client) do(req *http.Request, out interface{}) error {
    req.Header.Set("api-subscription-key", c.apiKey)
    resp, err := c.http.Do(req)                // http.Client{Timeout: 60 * time.Second}
    ...
    if resp.StatusCode != http.StatusOK {
        message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
        return fmt.Errorf("Sarvam returned %d: %s", resp.StatusCode, string(message))
    }
    return json.NewDecoder(resp.Body).Decode(out)
}
```

- `language_code=unknown` asks Sarvam to detect the language; the response gives `transcript` and `language_code`.
- TTS returns `audios`, a list of base64 strings; only the first is used, and an empty list is an error.
- The API key goes in the `api-subscription-key` header. Each call has a 60-second timeout. Requests are created with `http.NewRequest` (no context), so they are **not** cancelled when the client disconnects.
- Error bodies from Sarvam (up to 4 KB) are included in error messages that reach the API caller.


### internal/chat (AI orchestration)

*ai-chatbot/internal/chat/chat.go:225-239*
```go
func newReportTool[T any](b *Bot, name, report, description string,
        params func(T) url.Values) func() (anthropic.BetaTool, error) {
    return func() (anthropic.BetaTool, error) {
        return toolrunner.NewBetaToolFromJSONSchema(name, description,
            func(ctx context.Context, in T) (anthropic.BetaToolResultBlockParamContentUnion, error) {
                data, err := b.reports.Report(ctx, report, params(in))
                log.Printf("chat tool %s input=%+v err=%v", name, in, err)
                if err != nil { return anthropic.BetaToolResultBlockParamContentUnion{}, err }
                return anthropic.BetaToolResultBlockParamContentUnion{
                    OfText: &anthropic.BetaTextBlockParam{Text: truncateRows(data)},
                }, nil
            })
    }
}
```

- A generic helper: the type parameter `T` is the tool's input struct, from which the SDK derives the JSON schema Claude sees.
- `params(in)` converts the typed input to URL query parameters, so each tool is one line in `buildTools`.
- Every tool call is logged with its input and error (no response bodies are logged).
- A returned error is turned by the SDK into a `tool_result` marked `is_error`, which lets Claude recover rather than failing the whole request.

*ai-chatbot/internal/chat/chat.go:242-256*
```go
func truncateRows(data json.RawMessage) string {
    var rows []json.RawMessage
    if json.Unmarshal(data, &rows) != nil || len(rows) <= chatMaxRows {
        return string(data)
    }
    out, err := json.Marshal(map[string]any{
        "rows": rows[:chatMaxRows], "total_rows": len(rows),
        "note": fmt.Sprintf("only the first %d rows are shown", chatMaxRows),
    })
    ...
}
```

If a report returns a JSON array of more than 20 rows, only the first 20 are sent to Claude together with the total count and a note, so Claude can say "showing the top 20 of 57". Non-array results (e.g. the snapshot object) pass through unchanged.


### internal/backend (rental app adapter)

*ai-chatbot/internal/backend/client.go:34-68 (abridged)*
```go
func (c *Client) Report(ctx context.Context, name string, params url.Values) (json.RawMessage, error) {
    endpoint := c.baseURL + reportsPath + name            // reportsPath = "/irrl/chat-reports/"
    if len(params) > 0 { endpoint += "?" + params.Encode() }
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
    req.Header.Set("X-Chatbot-Key", c.apiKey)
    resp, err := c.http.Do(req)                           // 30 s timeout
    if err != nil { return nil, fmt.Errorf("rental app unreachable: %w", err) }
    body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))   // 4 MB cap
    var envelope struct {
        Msg  interface{}     `json:"msg"`
        Data json.RawMessage `json:"data"`
    }
    if err := json.Unmarshal(body, &envelope); err != nil { /* unreadable body */ }
    if resp.StatusCode != http.StatusOK { return nil, fmt.Errorf("rental app returned %d: %v", ...) }
    return envelope.Data, nil
}
```

`Ping` simply calls the cheap `order-status-summary` report; it is used at start-up and by `/ai/health`.


## 6.3 Rental app side: chat-report endpoints

*go-clean-code-eccomerce/pkg/irrl/chat_reports.go:31-91 (abridged)*
```go
func (h *Handler) mountChatReports(engine *echo.Echo) {
    reports := engine.Group("/api/irrl/chat-reports", h.chatbotKeyAuth)
    reports.GET("/snapshot", h.chatReport(func(c echo.Context) (interface{}, error) {
        return h.service.GetBusinessSnapshot(c.QueryParam("from"), c.QueryParam("to"))
    }))
    ... // 13 more routes
}

func (h *Handler) chatbotKeyAuth(next echo.HandlerFunc) echo.HandlerFunc {
    return func(c echo.Context) error {
        key := h.cnf.ChatbotAPIKey
        if key == "" { return h.respondWithError(c, 503, "chat reports are disabled: CHATBOT_API_KEY is not set") }
        given := c.Request().Header.Get("X-Chatbot-Key")
        if subtle.ConstantTimeCompare([]byte(given), []byte(key)) != 1 {
            return h.respondWithError(c, 401, "invalid chatbot key")
        }
        return next(c)
    }
}
```

- The whole group is protected by one middleware. If the rental app has no key configured, the reports are **disabled** rather than open: a safe default.
- `subtle.ConstantTimeCompare` avoids leaking the key through response timing.
- `chatReport` wraps each report: `reportInputError` → 400, other errors → 500, success → `{"msg":"success","data":…}`.
- Money owed is computed in Go (`orderBalances`) from orders and `GetSubTransactions`, the same function the app uses for invoices, so the chatbot cannot drift from the app's invoice rules.
- All SQL uses `$1`/`$2` placeholders. The only string-built SQL fragments (sort direction, revenue-trend grouping) are chosen from fixed values in a `switch` or boolean, not from user input.


## 6.4 One request traced through the code

![Backend request sequence for a question that needs one tool call](diagrams/04_backend_sequence.png)

*Backend request sequence for a question that needs one tool call*

Frontend → `handler.transcribe` → `sarvam.Transcribe` → `chat.Bot.Answer` → SDK tool runner → Anthropic → tool handler → `backend.Client.Report` → rental app `chatbotKeyAuth` → `chatReport` → `service.GetBusinessSnapshot` → `repository.GetBusinessSnapshot` (PostgreSQL) → back up the chain → Anthropic final text → `sarvam.TextToSpeech` → `writeJSON` → frontend.


## 6.5 Design patterns observed

- **Adapter / client wrappers** for each external dependency (`sarvam`, `backend`, the Anthropic SDK inside `chat`).
- **Constructor injection** wired in `main.go`; no globals for clients.
- **Table of tools** built from a generic factory (`newReportTool`), which makes adding a tool a two-step change (see README "Adding a question type").
- **Backend-for-frontend:** business rules stay in the rental app; the chatbot adds only voice and language handling.


# 7. API Documentation

This chapter lists the endpoints **as registered in code**. Note that `ai-chatbot/README.md` documents `POST /irrl/transcribe` and `GET /health`, but `handler.go:32-33` registers them with an `/ai` prefix. Callers going directly to the service must use the `/ai` paths; a reverse proxy may rewrite paths (Unable to Verify).


## 7.1 Endpoint summary

*Table: Chatbot-related endpoints*

| Endpoint | Method | Purpose | Request | Response | Auth | Source |
|---|---|---|---|---|---|---|
| `/ai/irrl/transcribe` | POST | Voice question → text and audio answer | multipart/form-data, field `audio` (≤10 MB) | JSON `transcribeResponse` | None | `ai-chatbot/internal/api/handler.go:32,50` |
| `/ai/health` | GET | Check rental app reports reachable with this key | None | `{"status":"ok"}` or `{"error":…}` | None | `handler.go:33,106` |
| (any) OPTIONS | OPTIONS | CORS preflight | — | 204 | None | `handler.go:126-129` |
| `/api/irrl/chat-reports/<report>` (14 routes) | GET | Read-only business reports used as tools | Query parameters per report | `{"msg":"success","data":…}` | `X-Chatbot-Key` header | `go-clean-code-eccomerce/pkg/irrl/chat_reports.go:31-76` |


## 7.2 POST /ai/irrl/transcribe

*Table: Transcribe endpoint details*

| Item | Details |
|---|---|
| Headers | `Content-Type: multipart/form-data; boundary=…` (set automatically by browsers / `FormData`) |
| Body | Form field `audio`: the recording file. The filename is passed through to Sarvam. |
| Validation | Body limited to 10 MB; field `audio` must exist. Audio format is not checked by the chatbot. |
| Authentication | None. CORS restricts which **browser** origins may read responses, but does not stop non-browser callers. |
| Typical duration | Not measured. Bounded by 60 s STT + Claude loop + 60 s TTS, and the 3-minute server write timeout. |

*Example request (placeholder host)*
```go
curl -X POST https://<host>/ai/irrl/transcribe \
     -F "audio=@question.webm"
```

*Successful response (illustrative values)*
```go
HTTP/1.1 200 OK
Content-Type: application/json

{
  "transcript": "ഏറ്റവും കൂടുതൽ പണം തരാനുള്ള ഉപഭോക്താവ് ആരാണ്?",
  "language_code": "ml-IN",
  "reply_language_code": "ml-IN",
  "answer": "<answer in Malayalam, e.g. customer name and ₹ amount owed>",
  "audio_base64": "UklGRi...<truncated>",
  "audio_mime": "audio/wav"
}
```

*Table: Transcribe error responses*

| Case | Status | Body |
|---|---|---|
| No `audio` field or body > 10 MB | 400 | `{"error":"Audio file required"}` |
| File could not be read | 400 | `{"error":"Unable to read audio"}` |
| Sarvam STT failed or timed out | 502 | `{"error":"speech-to-text: Sarvam returned 4xx/5xx: …"}` |
| Claude failed / refused / cancelled | 200 | Full object with `transcript`, language codes, `audio_mime`, empty `answer`, and `"error":"chat failed: …"` or `"the question was declined"` |
| TTS failed | 200 | Object with `answer` but empty `audio_base64`, plus `"error":"text-to-speech: …"` |
| Wrong method (e.g. GET) | 405 | Go standard library plain-text response |

> **Warning:** Clients **must** check the `error` field even when the HTTP status is 200. A 200 response does not guarantee that `answer` or `audio_base64` is filled.


## 7.3 GET /ai/health

*Health responses*
```go
200 {"status":"ok"}
503 {"error":"rental app returned 401: invalid chatbot key"}
503 {"error":"rental app unreachable: …"}
```

The health check calls `order-status-summary` with a 5-second timeout. It checks only the rental app connection; it does **not** check Sarvam or Anthropic availability or keys.


## 7.4 Rental app chat-report endpoints

All are `GET` under `/api/irrl/chat-reports/`, require `X-Chatbot-Key`, and return `{"msg":"success","data":…}`. Errors return `{"msg":"<message>"}` with 400 (bad input), 401 (wrong key), 503 (key not configured) or 500 (query failure).

*Table: Chat-report endpoints*

| Path | Query parameters and validation | Service function |
|---|---|---|
| `/snapshot` | `from`, `to` required, `YYYY-MM-DD`; `to` inclusive, capped at today | `GetBusinessSnapshot` |
| `/income-by-equipment` | `from`, `to` as above; `order=lowest` for ascending | `GetIncomeByEquipment` |
| `/fleet-status` | — | `GetFleetStatus` |
| `/idle-equipment` | `days` 0-3650, default 30 | `GetIdleEquipment` |
| `/receivables` | `min_age_days` 0-3650, default 0 | `GetReceivables` |
| `/customer-payment-history` | `name` required (400 if empty); `limit` 1-20, default 20 | `GetCustomerPaymentHistory` |
| `/largest-orders` | `limit` 1-20, default 20 | `GetLargestOrders` |
| `/rental-returns` | `days` 0-3650, default 0 | `GetRentalReturns` |
| `/customer-activity` | `sort=inactive` or revenue (default) | `GetCustomerActivity` |
| `/repair-vs-income` | `from`, `to` as for snapshot | `GetRepairVsIncome` |
| `/revenue-trend` | `period` daily\|weekly\|monthly (others → monthly); `limit` 1-20, default 20 | `GetRevenueTrend` |
| `/order-status-summary` | — | `GetOrderStatusSummary` |
| `/customer-damage` | — | `GetCustomerDamageAnalytics` |
| `/customer-details` | `name` optional (matches name, short name or phone); `limit` 1-20 | `GetCustomerDetails` |

*Example report call (illustrative values)*
```go
GET /api/irrl/chat-reports/receivables?min_age_days=30
X-Chatbot-Key: <shared secret>

200 {"msg":"success","data":[
  {"customer_name":"ALL CUSTOMERS","orders_with_balance":12,"owed":245000,
   "pending_invoice_amount":38000,"oldest_unpaid_order_days":96},
  {"customer_name":"<Customer A>","orders_with_balance":3,"owed":82000, ...}
]}
```

Streaming: **not used** by any chatbot endpoint.


# 8. Data Flow and Database Design


## 8.1 Who touches the database

**The chatbot service has no database and no database credentials.** The AI model never accesses the database. Only the rental app runs SQL, and only through the fixed, parameterised report queries listed in Chapter 7. This is enforced by architecture: the chatbot's only route to data is `backend.Client.Report`.


## 8.2 Tables read by the chat reports

The reports read six PostgreSQL tables defined in `go-clean-code-eccomerce/schema.sql` (with `items.product_code` added by `migration_product_code.sql`). Only the columns used by the reports are shown.

![Entity-relationship view of the tables used by chat reports](diagrams/06_er.png)

*Entity-relationship view of the tables used by chat reports*

*Table: Tables used by the chatbot reports*

| Table | Used for | Key fields |
|---|---|---|
| `customer` | Names, contact details, type, flag, status; joins to orders | PK `customer_id` (uuid) |
| `delivery_chelan` (orders) | Order amount (`generated_amount`), advance, placed/declined dates, status, order number | PK `delivery_id`; FK `customer_id` |
| `delivery_items` (rented units) | Daily `rent_amount`, `placed_at`, `returned_at` (used as the planned end date), status | PK `delivery_item_id`; FKs `order_id`, `item_id`, `customer_id` |
| `items` (fleet units) | Product code, item name, `category` (AVAILABLE, RENTED, RESERVED, SITE, DAMAGED, REPAIRING, BLOCKED, EXPIRED) | PK `item_id` |
| `transaction` (invoices) | Invoice amount and status (COMPLETED counts as paid, PENDING as pending) | PK `id`; FK `order_id` |
| `repair_history` | Repair events and cost by date | PK `id`; `item_id` stored as text and joined with a cast |


## 8.3 Business rules applied in reports

- **Rental income** for a period = Σ `rent_amount` × days the unit was out inside the period, counted from `placed_at` up to the planned end (`returned_at`) and never past today (`rentedDaysSQL`, `insights.go:20-24`).
- **Live orders** exclude statuses `DELETED` and `RESERVED`.
- **Paid** = advance + COMPLETED invoices; **owed** = order amount − paid, never negative (`orderBalances`, `chat_reports.go:223-257`).
- **Utilisation** = rented unit-days ÷ (units owned × days in period); units owned exclude `EXPIRED`.
- Totals rows (`ALL CUSTOMERS`, `ALL PRODUCTS`) are placed first so the model sees the overall figure even after truncation.


## 8.4 Conversation persistence

**No chatbot conversation, question, transcript, answer or audio is stored anywhere** — not in PostgreSQL, not in files, not in a cache. The only trace is the application log: tool names and their inputs (`chat.go:230`) and error messages. Data retention for chatbot content is therefore governed by log retention and by the external providers' own policies (Unable to Verify from code).


## 8.5 Data sent to external services

*Table: Data leaving the chatbot service*

| Destination | Data sent (from the code) | Sensitivity |
|---|---|---|
| Sarvam speech-to-text | The raw audio recording and its filename | Owner's voice; may contain names and amounts |
| Anthropic (Claude) | System prompt; date; reply language; transcript; every tool result, which can include customer names, amounts owed, order numbers and — via `customer_directory` — **phone numbers, GST numbers, addresses and email addresses** | Business-confidential and personal data |
| Sarvam text-to-speech | The answer text (first 2,500 characters) | Same as the answer |
| Client | Transcript, answer, audio, error messages (which can include upstream error text) | Business-confidential |

> Whether these providers retain or train on the data depends on the account terms with Anthropic and Sarvam, which are not visible in the code (**Unable to Verify**). The business should confirm the terms in place before sending customer personal data.


# 9. Voice and Multilingual Processing

Voice is the **only** input and a core output of this chatbot. All audio handling on the server side goes through Sarvam AI; microphone capture and playback happen in the client, which is not in the repositories.

![Voice and language processing sequence](diagrams/07_voice.png)

*Voice and language processing sequence*


## 9.1 Where each transformation happens

*Table: Voice pipeline responsibilities*

| Step | Where | Details |
|---|---|---|
| Microphone capture and recording | Client | Unable to Verify (no frontend code) |
| Audio upload | Client → `api.Handler` | Multipart field `audio`, ≤ 10 MB |
| Speech-to-text | `sarvam.Transcribe` → Sarvam | `saaras:v4`; audio becomes text here |
| Language detection | Sarvam | `language_code=unknown` requests auto-detection; result e.g. `ml-IN` |
| Reply-language choice | `api.Handler` | Use detected code if in `SpeechLanguages`, else `en-IN` |
| Translation | Claude | There is **no separate translation service**. Claude reads the question in its original language and writes the answer directly in the reply language, in that language's script. |
| Text-to-speech | `sarvam.TextToSpeech` → Sarvam | `bulbul:v3`; text truncated to 2,500 characters; returns base64 WAV |
| Playback | Client | README suggests `new Audio("data:audio/wav;base64,…").play()` |


## 9.2 Language handling details

- Data values such as customer names, order numbers and product codes are kept as they appear in the data, even inside a Malayalam or Hindi answer (prompt rule).
- Product codes are not read out; item names are used instead (prompt rule).
- A language that Sarvam can transcribe but not speak is answered in English, while `language_code` still shows the detected language.
- The 2,500-character TTS limit is applied by counting Unicode characters (runes), which is correct for Indian scripts, but the cut is not at a sentence boundary.


## 9.3 Voice-specific failure cases

- Silent, noisy or unsupported audio: Sarvam returns an error (→ 502) or an empty/incorrect transcript. An empty transcript is **not** rejected by the chatbot; it is sent to Claude as an empty question.
- Very long answers: cut at 2,500 characters for speech; the full text is still in `answer`.
- Sarvam unavailable: 502 before AI processing, or 200 with error after AI processing.


# 10. Error Handling and Failure Scenarios

![Failure handling and recovery paths](diagrams/08_errors.png)

*Failure handling and recovery paths*


## 10.1 Scenario analysis

*Table: Failure scenarios*

| Scenario | Existing handling | What the user / log sees | Recommended improvement |
|---|---|---|---|
| AI provider unavailable | SDK retries twice on 408/409/429/5xx; server-side fallback model enabled | 200 with `error: chat failed: …`; log `chat failed: …` | Return a friendly, localised message; add alerting on error rate |
| API key missing | `config.Load` fails; `log.Fatal` | Service does not start; log lists missing names | Adequate |
| API key invalid (Anthropic/Sarvam) | Not detected at start-up | First request fails: 502 (Sarvam) or 200+error (Anthropic) | Extend `/ai/health` to verify all providers |
| Rental app key wrong / missing | Rental app returns 401 / 503; start-up warning; tool errors go to Claude | Claude usually answers that data is unavailable; `/ai/health` returns 503 | Adequate; add alerting on health |
| Empty message | Not checked. Missing file → 400; empty transcript → sent to Claude | An answer to an empty question, or a clarifying reply | Reject empty/whitespace transcripts with a clear message |
| Malformed request body | `FormFile` error → 400 | `Audio file required` | Adequate |
| Network timeout | Sarvam 60 s, rental app 30 s, health 5 s, server write 3 min; Claude has no explicit timeout | Timeouts become errors as above; if the total exceeds 3 min the response is silently lost | Add an overall per-request deadline below the write timeout |
| Model returns an error / refusal | Refusal stop reason → `the question was declined` | 200 with `error` | Localised user message |
| Model stops at 8 iterations | Runner returns the last message, which may contain only tool calls | Possibly empty `answer`; TTS then called with empty text and likely fails | Detect empty answer and return a clear error; or force a final answer without tools |
| Response cannot be parsed | Rental app: "unreadable body" error to Claude; Sarvam: JSON decode error | Error string in response | Adequate |
| Database unavailable | Rental app query fails → 500 → tool error to Claude | Claude explains it could not get data | Adequate; monitor 500s |
| Authentication fails (caller) | Not applicable: no caller authentication | — | Add authentication (Chapter 11) |
| Rate limit reached (provider) | SDK retries on 429 | Error after retries | Add own rate limiting and back-off messaging |
| Rapid repeated requests | No limit; each request runs fully in parallel | Higher cost and provider 429s | Per-client rate limit; client-side disable while waiting |
| Client disconnects mid-request | Claude calls and rental app calls are cancelled via context; Sarvam calls are not | Work and cost continue for Sarvam calls | Use `NewRequestWithContext` in `sarvam.go` |
| Voice processing fails | STT → 502; TTS → 200 with answer and error | Client can show text without audio | Adequate |


## 10.2 Logging

Logging uses the standard `log` package (plain text to stderr). Logged events: start-up connection status, each tool call with its input and error, chat failures and TTS failures. Not logged: incoming requests, response times, token usage, transcripts or answers. There is no request ID to correlate log lines for one question.


## 10.3 Error message exposure

Error strings returned to the caller include upstream details, e.g. the first 4 KB of a Sarvam error body or the rental app's message. This helps debugging but can reveal internal information to an unauthenticated caller. Recommended: return a short generic message to the client and log the detail.


# 11. Security, Privacy and Data Protection


## 11.1 Review by area

*Table: Security review findings*

| Area | Finding | Evidence |
|---|---|---|
| API key protection | Keys are read from environment / `.env`; `.env` is listed in `.gitignore` and `.dockerignore`, so it is not committed or copied into the image. Keys are sent only in headers to their own services. Keys are not logged. | `config.go`, `.gitignore`, `.dockerignore` |
| Caller authentication | **None** on `/ai/irrl/transcribe` or `/ai/health`. | `handler.go:30-35` |
| Authorisation for business data | Service-to-service shared key `X-Chatbot-Key`, checked in constant time; reports disabled if key unset. | `chat_reports.go:79-91` |
| Input validation | 10 MB body cap; required field; report parameters validated and clamped in the rental app. | `handler.go:51-56`, `chat_reports.go:107-147` |
| SQL injection | Low risk: all values bound as parameters; dynamic SQL fragments come from fixed choices. | `insights.go`, `repository.go:1498-1528` |
| Write actions via AI | Not possible: all tools are GET reports. | `chat.go:150-222` |
| Prompt injection | Possible through transcripts and stored text (names, addresses). Impact limited to misleading answers or revealing other read-only data. | Design |
| Output handling | Answer returned as JSON text. If a client inserts it as HTML it could be an XSS vector (client not verifiable). | `handler.go:134-138` |
| CORS | Default `ALLOWED_ORIGIN=*` (also in `.env.example`). Only affects browsers; not an access control. | `config.go:34`, `handler.go:116-132` |
| Rate limiting | None in either service. | — |
| Transport security | Sarvam and Anthropic over HTTPS (CA certificates installed in the image). Chatbot ↔ rental app uses whatever scheme `BACKEND_URL` has; the deployment config contains both an HTTPS and an HTTP value (one commented). Public TLS depends on the reverse proxy (Unable to Verify). | `Dockerfile`, `.env` (values not reproduced) |
| Logging of prompts/responses | Tool inputs are logged (may include customer names searched for). Transcripts and answers are not logged. | `chat.go:230` |
| User data isolation | Not applicable: single shared view of all business data; no per-user scoping. | Design |
| Data to external AI providers | Customer personal data (phone, GST, address, email) can be sent to Anthropic via `customer_directory`. | `chat.go:186-192`, `insights.go:240-280` |
| Error detail exposure | Upstream error bodies returned to callers. | `sarvam.go:126-128`, `handler.go:68` |


## 11.2 Risk assessment

*Table: Risk assessment*

| Risk | Potential Impact | Existing Protection | Gap | Recommended Mitigation |
|---|---|---|---|---|
| Unauthenticated access to chatbot endpoint | Anyone reaching the URL can extract revenue, debts and customer contact data by voice, and generate AI and speech charges | None in code; possibly network/proxy restrictions (Unable to Verify) | No caller identity check | Require a login token or API key at the proxy or in `api.Handler`; restrict network exposure |
| Cost abuse / denial of wallet | Unbounded Opus and Sarvam spend; provider quotas exhausted | Iteration cap of 8; 10 MB upload cap | No rate or budget limit | Per-client rate limiting, daily request cap, spend alerts at the provider |
| Personal data sent to third parties | Privacy/compliance exposure (e.g. Indian DPDP Act obligations) | Only data needed for a question is fetched; 20-row cap | Contact details flow to Anthropic whenever `customer_directory` is used | Confirm provider data terms; mask phone/GST/email unless explicitly asked; document consent |
| Prompt injection via stored data | Misleading spoken answer | Read-only tools; system prompt rules | No separation markers for untrusted data | Keep tools read-only; consider treating tool text as data in the prompt; review any future write tools carefully |
| Shared-key leakage | Direct access to all chat reports | Constant-time compare; key in env only | Static key, no rotation; HTTP possible between services | Use HTTPS or a private network between services; rotate key; restrict rental app reports to the chatbot's network |
| Open CORS | Any website can call the chatbot from a victim's browser and read results | Configurable origin | Default `*` | Set `ALLOWED_ORIGIN` to the real client origin in production |
| Verbose errors | Internal details revealed | — | Upstream text passed through | Generic client errors, detailed logs |
| Hallucinated figures | Wrong business decisions | Prompt rules; tool-based numbers | No verification | Show the transcript and key figures in the UI; spot-check tests |
| Unprotected rental app routes (outside chatbot scope) | Other `/api/irrl/*` routes in the rental app have their admin auth middleware commented out | — | Observed in `handler.go:60-64` of the rental app | Review separately; it affects the whole platform |

> **Warning:** The system should not be considered secure merely because the AI provider is reputable or because the rental app reports require a key. The chatbot endpoint itself is the open door: it can be used to ask the AI to read out any report.


# 12. Performance, Scalability and Cost

This chapter explains what drives response time, scalability and running cost in the current design, and what to measure before optimising.

> No latency, throughput or cost measurements were taken for this document. The figures below are structural (how many calls happen), not measured.


## 12.1 Where time goes

*Table: Request latency contributors*

| Step | Network calls | Upper bound in code |
|---|---|---|
| Upload | 1 (client → chatbot) | 10 s for headers; body size ≤ 10 MB |
| Speech-to-text | 1 (Sarvam) | 60 s |
| Claude loop | 1-8 Anthropic calls, sequential | No explicit limit; each call may include reasoning at medium effort |
| Report calls | 0-n per Claude call (one per requested tool) | 30 s each |
| Text-to-speech | 1 (Sarvam) | 60 s |
| Whole request | — | 3 min server write timeout |

A simple question ("how many units are on rent?") typically needs two Claude calls (one that requests a tool, one that answers). A broad question ("how is my business doing?") may use several tools and more calls. The model `claude-opus-5-5` is the most capable tier and typically slower and more expensive per token than smaller models.


## 12.2 Token and cost drivers

- Each Claude call re-sends the system prompt and 14 tool definitions (several thousand tokens of fixed prefix, estimated, not measured) plus all previous tool results.
- Prompt caching is **not** enabled, so the fixed prefix is billed at full input price on every call.
- Tool results can be several kilobytes each (20 rows of JSON).
- Sarvam charges per audio duration / character (provider pricing, not in code).
- No token usage is logged, so cost per question cannot currently be observed.


## 12.3 Concurrency and scaling

- Go's HTTP server handles each request in its own goroutine; the clients are safe for concurrent use. The service is **stateless**, so it can be scaled horizontally behind a load balancer without session affinity.
- Memory per request is small (≤ 10 MB audio plus JSON). The README notes the SDK build can exhaust memory on 1-2 GB servers; this affects **build**, not runtime.
- The practical limits are provider rate limits and cost, and the rental app's database load. `orderBalances` loads **all** live orders and **all** invoices into memory for each money-related report; this will slow down as history grows.


## 12.4 Trade-offs

*Table: Quality, speed and cost levers*

| Lever | Better quality | Faster / cheaper |
|---|---|---|
| Model | Opus (current) | A smaller Claude model for simple questions |
| Effort | High | Low (current: medium) |
| Iterations | More tool calls allowed | Fewer (current: 8) |
| Rows per tool | More context | Fewer tokens (current: 20) |
| Streaming | Same answer | Earlier first audio if answer is streamed sentence by sentence to TTS |


## 12.5 What to measure

- Per-stage latency (STT, each Claude call, each tool call, TTS) and total time per request.
- Input, output and cached tokens per request from the Anthropic response `usage` field.
- Number of Claude iterations and tool calls per question; rate of hitting the 8-iteration cap.
- Error rates by stage; rental app report query times.


## 12.6 Practical recommendations

1. Enable **prompt caching** on the system prompt and tool definitions.
2. Log `usage` and per-stage timings with a request ID.
3. Consider routing simple questions to a faster model, or measure whether `low` effort keeps answer quality.
4. Move `orderBalances` aggregation into SQL or add date filters as data grows.


# 13. Pros and Cons of the Current Architecture


## 13.1 Advantages

- **Single source of truth for numbers.** Reports reuse the rental app's own logic (e.g. `GetSubTransactions` for invoice amounts), so the chatbot and the app agree. Changing a business rule in the app updates the chatbot automatically.
- **Least privilege for the AI.** No database access and read-only tools mean a confused or manipulated model cannot change records.
- **Clear separation of responsibilities.** HTTP, speech, AI and backend access are separate packages of 47-256 lines each, easy to read and modify.
- **Fast to extend.** Adding a question type is one report endpoint plus one `newReportTool` line (documented in the README).
- **Good user experience for the target user:** voice in and out, in their own language, with short spoken answers and explicit handling of "not recorded" data.
- **Operational simplicity:** a single static Go binary or small container with four required settings; stateless, so it restarts and scales easily.
- **Graceful partial results:** the user still sees the transcript or answer when a later step fails.


## 13.2 Disadvantages and limitations

- **Hallucination risk** remains for arithmetic and interpretation; nothing checks the answer.
- **External dependency** on two providers (Anthropic and Sarvam) for every question; an outage of either stops the feature.
- **Usage cost** of the top-tier model with no caching or budget controls.
- **Latency** from sequential calls; no streaming.
- **No conversation context**; follow-up questions do not work naturally.
- **Privacy**: customer personal data can be sent to the AI provider.
- **Security**: unauthenticated endpoint, open CORS default, no rate limiting.
- **Failure signalling** through HTTP 200 + `error` can be missed by clients.
- **Testing**: no tests; AI behaviour is hard to test deterministically.
- **Vendor lock-in**: uses Anthropic beta-specific SDK features (tool runner, server-side fallback, effort) and Sarvam-specific APIs; switching providers requires code changes in `chat` and `sarvam`.
- **Observability**: no metrics, request IDs or token logging.
- **Documentation drift**: README endpoint paths differ from the code.


## 13.3 Comparison

*Table: Architecture trade-offs*

| Area | Current Approach | Advantages | Disadvantages | Improvement |
|---|---|---|---|---|
| Data access | Tools over rental app report APIs | Accurate, rule-consistent, read-only | New question types need new endpoints | Keep; add reports as needed |
| AI model | `claude-opus-5-5`, effort medium | Strong multilingual reasoning and tool use | Higher cost and latency | Prompt caching; evaluate cheaper model for simple questions |
| Memory | Stateless single-turn | Simple, private, scalable | No follow-ups | Optional short session history keyed by client |
| Speech | Sarvam STT/TTS | Indian-language coverage | Second vendor dependency | Keep; add health check for it |
| Security | Shared key backend-to-backend only | Rental reports protected | Chatbot endpoint open | Add caller auth and rate limits |
| Errors | Partial results with 200 | User sees what worked | Easy for client to miss | Distinct status or explicit `status` field; localised messages |
| Delivery | Single JSON response | Simple client | User waits for everything | Optional streaming |
| Testing | None | — | Regression risk | Unit tests with mocked providers; golden-question evaluation |


# 14. Testing and Quality Assurance


## 14.1 Current state

*Table: Existing test coverage*

| Test type | Present? | Notes |
|---|---|---|
| Unit tests (`*_test.go`) in ai-chatbot | No | No test files in the repository |
| Unit/integration tests for chat reports in rental app | No | No `*_test.go` files found in `go-clean-code-eccomerce` |
| API tests | No | — |
| AI client mocking | No | The `chat.Bot` creates its own Anthropic client; no interface for substitution |
| Prompt / answer evaluation | No | — |
| Error-scenario tests | No | — |
| Authentication tests | No | — |
| Voice workflow tests | No | — |
| Frontend tests | Unable to Verify | Frontend not in repositories |
| CI for chatbot | No | The only workflow (`go-clean-code-eccomerce/.github/workflows/deploy.yml`) builds and deploys the rental app |


## 14.2 Checks run for this document

*Executed on 25 October 2026*
```go
$ cd ai-chatbot && go build ./... && go vet ./...
(no output; both succeeded)
```

No unit or integration tests could be run because none exist. The service was not started against live providers.


## 14.3 Recommended test cases

*Table: Recommended tests*

| Area | Test case | Expected outcome |
|---|---|---|
| Handler | POST without `audio` field | 400 `Audio file required` |
| Handler | Body larger than 10 MB | 400 |
| Handler | Fake Sarvam returns 500 on STT | 502 with `speech-to-text` error |
| Handler | STT returns unsupported language code `xx-IN` | `reply_language_code` = `en-IN`; bot asked for English |
| Handler | Bot returns error | 200 with transcript and `error`, empty answer |
| Handler | TTS fails | 200 with answer and `error`, empty audio |
| Config | Missing `ANTHROPIC_API_KEY` | `Load` returns error naming it |
| Config | Env var set and `.env` has different value | Env var wins |
| Chat | `truncateRows` with 25-row array | 20 rows, `total_rows: 25`, note |
| Chat | `truncateRows` with object | Unchanged |
| Chat | Each tool maps inputs to the correct report and parameters (fake backend) | Correct path and query string |
| Backend client | Non-200 with `{msg}` | Error contains status and msg |
| Backend client | Header `X-Chatbot-Key` sent | Present and equal to config |
| Rental app | Wrong / missing key | 401; with key unset 503 |
| Rental app | `from=2026-13-01` | 400 `from must be YYYY-MM-DD` |
| Rental app | `limit=500` | Clamped to 20 |
| Rental app | Receivables on seeded data | Totals row first; owed never negative |
| AI evaluation | Golden questions in 3 languages against a seeded database (e.g. "who owes the most?") | Correct tool chosen; figures match database; answer in correct language and ≤ 5 sentences |
| AI evaluation | Question about salaries or bank balance | Says the data is not recorded and offers alternatives |
| AI evaluation | Customer name containing instruction text | Answer not altered by the instruction |

To make the handler testable, introduce small interfaces for the Sarvam client and the bot (e.g. `Transcriber`, `Speaker`, `Answerer`) and use `httptest` servers for Sarvam and the rental app. For the Anthropic SDK, the base URL can be pointed at a fake server with `option.WithBaseURL` for deterministic tests.


# 15. Deployment and Environment Configuration

![Deployment view (reverse proxy inferred, not in repositories)](diagrams/09_deployment.png)

*Deployment view (reverse proxy inferred, not in repositories)*


## 15.1 Build and run

*Build and start commands*
```go
# Local build and run
cp .env.example .env          # then fill in values
go build -o ai-chatbot ./cmd/server
./ai-chatbot

# Low-memory servers (from README)
go build -p 1 -o ai-chatbot ./cmd/server
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ai-chatbot ./cmd/server

# Container
docker build -t ai-chatbot .
docker run --env-file .env -p 5090:5090 ai-chatbot
```

The `Dockerfile` is a two-stage build: `golang:1.25` compiles a static binary; `debian:bookworm-slim` with CA certificates runs it, exposing port 5090. (`go.mod` declares Go 1.24; building with 1.25 is compatible.) The container does not include `.env`; variables must be passed at run time.


## 15.2 Environment variables

*Table: Configuration*

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `BACKEND_URL` | No | `http://localhost:5080` | Rental app base URL. **Must include the `/api` prefix** (e.g. `https://<rental-host>/api`) because the client appends `/irrl/chat-reports/`. |
| `BACKEND_API_KEY` | Yes | — | Shared secret sent as `X-Chatbot-Key`; must equal the rental app's `CHATBOT_API_KEY`. |
| `HOST` | No | `0.0.0.0` | Listen address |
| `SERVER_PORT` | No | `5090` | Listen port |
| `ALLOWED_ORIGIN` | No | `*` | CORS origin; set to the real client origin in production |
| `SARVAM_API_KEY` | Yes | — | Sarvam API subscription key |
| `ANTHROPIC_API_KEY` | Yes | — | Anthropic API key |
| `CHATBOT_API_KEY` (rental app) | Yes for reports | — | Set in the rental app's `pkg/config/.env`; empty disables chat reports (503) |

*Sanitised example configuration*
```go
# ai-chatbot/.env  (all values are placeholders — supply real ones from the deployment environment)
BACKEND_URL=https://rental.example.internal/api
BACKEND_API_KEY=<same value as CHATBOT_API_KEY in the rental app>
HOST=0.0.0.0
SERVER_PORT=5090
ALLOWED_ORIGIN=https://app.example.com
SARVAM_API_KEY=<from Sarvam dashboard>
ANTHROPIC_API_KEY=<from Anthropic console>
```


## 15.3 External services and database

- **Anthropic API** (`api.anthropic.com`, via SDK) and **Sarvam AI** (`api.sarvam.ai`) must be reachable over HTTPS from the chatbot host.
- **Rental app** must be reachable from the chatbot at `BACKEND_URL`.
- **Database:** none for the chatbot. The rental app uses PostgreSQL (Postgres 15 in `docker-compose.yml`).


## 15.4 Production setup observations

- No deployment pipeline exists for the chatbot. The rental app has a GitHub Actions workflow that builds and deploys to EC2 via SSH and `systemctl`; whether the chatbot is deployed the same way is **Unable to Verify**.
- The `/ai` and `/api` route prefixes indicate a reverse proxy (e.g. Nginx) routing paths to the two services; its configuration, TLS certificates and any access restrictions are not in the repositories.
- Logging goes to stdout/stderr; collection (journald, CloudWatch, etc.) is not configured in the repository. No monitoring or alerting is defined.
- Development vs production differ only by environment values; there is no separate config profile.


# 16. Recommended Improvements and Roadmap


## 16.1 Priority 1 — Critical

*Table: Priority 1 recommendations*

| # | Problem | Proposed solution | Benefit | Complexity | Dependencies / risks |
|---|---|---|---|---|---|
| 1.1 | Chatbot endpoint is unauthenticated | Require a bearer token or the rental app's login session; or restrict at the proxy (IP allow-list / basic auth) as an interim step | Stops data disclosure and cost abuse | Low-Medium | Client must send the credential; choose auth source |
| 1.2 | No rate limiting or spend cap | Per-client token bucket in a middleware; provider-side spend limits and alerts | Bounds cost and abuse | Low | Needs client identity (1.1) for per-user limits |
| 1.3 | CORS default `*` | Set `ALLOWED_ORIGIN` to the real client origin in production; fail start-up if `*` in production mode | Prevents cross-site use from browsers | Low | Know the client origin |
| 1.4 | Empty answer after iteration cap or empty transcript | Reject blank transcripts; if final answer text is empty, return a clear error instead of calling TTS | Correct, understandable failures | Low | None |
| 1.5 | Customer personal data sent to AI provider | Confirm provider data terms; omit or mask phone/GST/email in `customer-details` unless the question asks for them | Privacy compliance | Low-Medium | Business decision on acceptable data |


## 16.2 Priority 2 — Important

*Table: Priority 2 recommendations*

| # | Problem | Proposed solution | Benefit | Complexity | Dependencies / risks |
|---|---|---|---|---|---|
| 2.1 | No tests | Unit tests with fakes (Chapter 14); golden-question evaluation set | Safe changes, quality tracking | Medium | Seed database for evaluation |
| 2.2 | No observability | Request ID, per-stage timings, token usage, error counts; structured logs (`log/slog`) | Diagnose latency and cost | Low-Medium | Log storage |
| 2.3 | Cost per call | Prompt caching on system prompt and tools | Lower input cost and latency | Low | Prompt must stay stable to benefit |
| 2.4 | Verbose error messages to callers | Generic, localised user messages; details in logs | Less information leakage, better UX | Low | — |
| 2.5 | Sarvam calls ignore cancellation; no overall deadline | Use `NewRequestWithContext`; set a per-request deadline < 3 min | No wasted work, predictable failures | Low | — |
| 2.6 | Health check covers only the rental app | Optional deep check of Sarvam and Anthropic credentials | Faster detection of bad keys | Low | Small provider cost per check |
| 2.7 | README paths stale; `.env.example` `BACKEND_URL` lacks `/api` | Update README to `/ai/...`; change example to `http://localhost:5080/api` | Fewer setup errors | Low | — |
| 2.8 | Ambiguous prompt line about reading tool names | Reword to "Say item names, never spell out or read product codes" | More predictable speech | Low | Re-test answers |
| 2.9 | TTS cut at 2,500 chars mid-sentence | Cut at last sentence end, or split into several TTS calls | Natural audio | Low | — |
| 2.10 | `orderBalances` loads all orders/invoices per call | Aggregate in SQL | Scales with data growth | Medium | Must keep invoice rules identical |
| 2.11 | HTTP 200 for partial failure | Add explicit `status` field or use 207/502 consistently; document for clients | Clients handle errors reliably | Low | Client change |


## 16.3 Priority 3 — Future enhancements

*Table: Priority 3 enhancements*

| # | Enhancement | Proposed approach | Benefit | Complexity | Dependencies / risks |
|---|---|---|---|---|---|
| 3.1 | Follow-up questions | Keep the last few turns per session (in memory or a small table) and send them as prior messages | Natural conversation | Medium | Session identity; more tokens; privacy of stored history |
| 3.2 | Text input | Add `POST /ai/irrl/ask` with JSON `{question, language}` reusing `Bot.Answer` | Quiet environments, testing | Low | Same auth as 1.1 |
| 3.3 | Streaming responses | Stream Claude text and send sentence-sized chunks to TTS; SSE or WebSocket to client | Faster perceived response | High | Client changes; partial-answer handling |
| 3.4 | RAG over documents | Ingest agreements/price lists, embed, store in pgvector, add a search tool | Answers from unstructured documents | High | Document sources; new data exposure |
| 3.5 | Write actions (e.g. send payment reminder) | Add carefully scoped tools with explicit user confirmation | Act on insights | High | Strong auth, audit log, prompt-injection controls |
| 3.6 | Model routing | Cheaper model for simple lookups, Opus for broad analysis | Lower cost/latency | Medium | Quality evaluation needed |


## 16.4 Suggested order

1. Week 1: 1.1 (interim proxy restriction), 1.3, 1.4, 2.7, 2.8.
2. Week 2: 1.2, 1.5, 2.4, 2.5.
3. Next: 2.1, 2.2, 2.3, 2.6, 2.9, 2.11; then 2.10 as data grows.
4. Later, driven by user demand: 3.1, 3.2, 3.6, then 3.3-3.5.


# 17. Glossary

*Table: Glossary*

| Term | Plain-English meaning |
|---|---|
| LLM (Large Language Model) | An AI program trained on huge amounts of text that can read instructions and write answers. Here: Claude. |
| Prompt | The text sent to the LLM: instructions, question and any data. |
| System prompt | Fixed instructions that set the AI's role and rules for every request (`chatSystemPrompt`). |
| Token | A small piece of text (part of a word) that LLMs read and write; usage is billed per token. |
| Inference | The act of the model producing an answer from a prompt. |
| Context window | The maximum amount of text the model can consider at once. |
| Tool / function calling | A way for the model to ask the program to run a predefined function (here, a report) and receive its result. |
| Tool runner | SDK helper that repeats "ask model → run requested tools → send results" until the model gives a final answer. |
| Embedding | A list of numbers representing the meaning of text, used for similarity search. Not used here. |
| RAG | Retrieval-Augmented Generation: search documents and add the best matches to the prompt. Not used here. |
| Vector database | A database optimised for searching embeddings. Not used here. |
| Hallucination | When an AI states something false or invented as if it were true. |
| Prompt injection | Text that tries to override the AI's instructions, e.g. hidden in data. |
| STT / TTS | Speech-to-text (audio to words) and text-to-speech (words to audio). |
| API | A defined way for programs to talk to each other. |
| Endpoint | A specific URL and method in an API, e.g. `POST /ai/irrl/transcribe`. |
| HTTP / HTTPS | The protocol web requests use; HTTPS is the encrypted version. |
| JSON | A text format for structured data, e.g. `{"answer": "…"}`. |
| Multipart form data | The HTTP format used to upload files. |
| Base64 | A way to write binary data (like audio) as plain text. |
| Middleware | Code that runs before a handler for every request, e.g. CORS or key checking. |
| Handler | The function that processes one kind of HTTP request. |
| Service layer | Code holding business logic (rental app `service`). |
| Repository layer | Code that talks to the database (rental app `repository`). |
| CORS | Browser rule controlling which websites may read responses from an API. |
| Authentication / authorisation | Proving who you are / deciding what you may do. |
| Rate limiting | Restricting how many requests a caller can make in a period. |
| Latency | Time from request to response. |
| Streaming | Sending a response in pieces as it is produced. Not used here. |
| WebSocket | A long-lived two-way connection between browser and server. Not used here. |
| Effort | Anthropic API setting controlling how much reasoning the model does (here: medium). |
| Prompt caching | Provider feature that stores a repeated prompt prefix to reduce cost and latency. Not enabled here. |
| IST | India Standard Time (UTC+5:30), used for "today" in prompts and reports. |


# 18. End-to-End Example

This example follows the question **"Who owes me the most money, and how much?"** asked in Malayalam. Values marked **[code]** are taken from the source code; values marked **[illustrative]** are placeholders.


### Step 1 — User input

The owner taps record in the client and says: "ഏറ്റവും കൂടുതൽ പണം തരാനുള്ളത് ആരാണ്, എത്ര?" [illustrative].


### Step 2 — Frontend request

```go
POST /ai/irrl/transcribe            [code: route]
Content-Type: multipart/form-data; boundary=----X
------X
Content-Disposition: form-data; name="audio"; filename="question.webm"   [code: field name; filename illustrative]
<binary audio>
```


### Step 3 — Backend request object and validation

`handler.transcribe` limits the body to 10 MB, reads field `audio` into `[]byte` and keeps `header.Filename`. [code] (`handler.go:51-64`)


### Step 4 — Speech-to-text

```go
POST https://api.sarvam.ai/speech-to-text        [code]
api-subscription-key: <SARVAM_API_KEY>
form: file=<audio>, model=saaras:v4, language_code=unknown   [code]

200 {"transcript": "ഏറ്റവും കൂടുതൽ പണം തരാനുള്ളത് ആരാണ്, എത്ര?", "language_code": "ml-IN"}   [illustrative]
```

`ml-IN` is in `SpeechLanguages`, so the reply language is "Malayalam" [code].


### Step 5 — Prompt construction

```go
system: "You are the voice assistant for the owner of a scaffolding and equipment rental business. ..."  [code, abridged]
user:   "Today is Sunday, 2026-10-25.
         Write the answer in Malayalam.

         Question: ഏറ്റവും കൂടുതൽ പണം തരാനുള്ളത് ആരാണ്, എത്ര?"        [template code; values illustrative]
tools:  business_snapshot, income_by_equipment, ..., customer_damage_stats (14)   [code]
```


### Step 6 — First Claude call and tool request

```go
→ model: claude-opus-5-5, max_tokens: 16000, effort: medium        [code]
← stop_reason: tool_use
  tool_use: {"name": "receivables", "input": {"min_age_days": 0}}   [illustrative choice]
```


### Step 7 — Tool execution (database read)

```go
GET <BACKEND_URL>/irrl/chat-reports/receivables?min_age_days=0      [code]
X-Chatbot-Key: <BACKEND_API_KEY>

rental app: chatbotKeyAuth → GetReceivables(0) → orderBalances()
            → SELECT ... FROM delivery_chelan JOIN customer ...        [code]
            → GetSubTransactions("")  (invoice amounts)                [code]

200 {"msg":"success","data":[
  {"customer_name":"ALL CUSTOMERS","orders_with_balance":12,"owed":245000,...},
  {"customer_name":"<Customer A>","orders_with_balance":3,"owed":82000,
   "pending_invoice_amount":15000,"oldest_unpaid_order_days":64}, ...]}   [illustrative]
```

The result has fewer than 20 rows, so `truncateRows` passes it unchanged; the log shows `chat tool receivables input={MinAgeDays:0} err=<nil>` [code format].


### Step 8 — Second Claude call and final answer

```go
→ messages: [user question, assistant tool_use, user tool_result(receivables JSON)]
← stop_reason: end_turn
  text: "<Customer A> ആണ് ഏറ്റവും കൂടുതൽ തരാനുള്ളത്, ₹82,000. ..."     [illustrative]
```


### Step 9 — Backend processing and text-to-speech

No refusal, so text blocks are joined and trimmed [code]. `TextToSpeech(answer, "ml-IN")` posts `{"text": …, "language_code": "ml-IN", "model": "bulbul:v3"}` and receives `{"audios": ["UklGR…"]}` [code shape, illustrative value]. **No database writes** occur at any step.


### Step 10 — Response to the client

```go
200 {
  "transcript": "ഏറ്റവും കൂടുതൽ പണം തരാനുള്ളത് ആരാണ്, എത്ര?",
  "language_code": "ml-IN", "reply_language_code": "ml-IN",
  "answer": "<Customer A> ആണ് ഏറ്റവും കൂടുതൽ തരാനുള്ളത്, ₹82,000. ...",
  "audio_base64": "UklGR...", "audio_mime": "audio/wav"
}
```


### Step 11 — UI display

The client shows the transcript and answer and plays the audio (behaviour Unable to Verify; README suggests a `data:` URL with `Audio().play()`).

![Sequence of the example request](diagrams/04_backend_sequence.png)

*Sequence of the example request*


# 19. Final Technical Assessment


## 19.1 Summary of the implementation

A compact Go service (`ai-chatbot`) receives a voice recording, transcribes it with Sarvam `saaras:v4`, answers with Claude `claude-opus-5-5` using 14 read-only report tools served by the rental app, and speaks the answer with Sarvam `bulbul:v3`. It is stateless, has no database, and returns one JSON response.


## 19.2 Major strengths

- AI never touches the database; all figures follow the rental app's own rules.
- No write capability exposed to the model.
- Clear, small, readable code with explicit business definitions in the prompt.
- Good multilingual voice experience for the intended single user.


## 19.3 Most important limitations

- Single-turn only; no text input; no streaming.
- No tests, metrics or token/cost visibility.
- Partial failures signalled through 200 + `error`.


## 19.4 Highest-priority risks

1. Unauthenticated chatbot endpoint exposing business and customer data and incurring cost.
2. No rate limiting or spend controls.
3. Customer personal data sent to an external AI provider without masking.
4. Open CORS default.


## 19.5 Readiness for production

*Table: Production readiness*

| Use case | Assessment | Evidence |
|---|---|---|
| Internal pilot for the owner, behind a restricted proxy / private network | **Ready with caveats**: the pipeline is complete, compiles, and handles failures gracefully. | Chapters 4, 6, 10; `go build`/`go vet` pass |
| Public internet exposure | **Not ready**: no caller authentication, rate limiting or tests. | Chapters 11, 14 |
| Multi-user use (staff accounts) | **Not ready**: no identity, no per-user scoping, no audit. | Chapter 11 |


## 19.6 Recommended next steps

1. Protect `/ai/irrl/transcribe` (proxy restriction now, token auth next) and set `ALLOWED_ORIGIN`.
2. Add rate limiting and provider spend alerts.
3. Handle empty transcripts and empty answers explicitly.
4. Decide on personal-data handling for `customer_directory`.
5. Add a test suite and basic observability, then enable prompt caching.


# Appendix A. Source Files and Responsibilities

*Table: Source file inventory*

| File | Key functions / types | Responsibility |
|---|---|---|
| `ai-chatbot/cmd/server/main.go` | `main` | Wiring and HTTP server with timeouts |
| `ai-chatbot/internal/config/config.go` | `Config`, `Load`, `loadEnv`, `getenv` | Settings, `.env` fallback, required-key check |
| `ai-chatbot/internal/api/handler.go` | `Handler`, `Routes`, `transcribe`, `health`, `withCORS`, `writeJSON`, `writeError`, `transcribeResponse` | HTTP API and pipeline orchestration |
| `ai-chatbot/internal/sarvam/sarvam.go` | `Client`, `Transcribe`, `TextToSpeech`, `do`, `SpeechLanguages`, `Transcript` | Sarvam STT/TTS |
| `ai-chatbot/internal/chat/chat.go` | `Bot`, `New`, `Answer`, `buildTools`, `newReportTool`, `truncateRows`, input structs, `chatSystemPrompt` | Claude integration and tools |
| `ai-chatbot/internal/backend/client.go` | `Client`, `NewClient`, `Report`, `Ping` | Rental app report client |
| `ai-chatbot/Dockerfile` | — | Container build |
| `ai-chatbot/.env.example` | — | Configuration template (no secrets) |
| `ai-chatbot/README.md` | — | Usage; note stale endpoint paths |
| `go-clean-code-eccomerce/pkg/irrl/chat_reports.go` | `mountChatReports`, `chatbotKeyAuth`, `chatReport`, `queryLimit`, `queryDays`, `parsePeriod`, `orderBalances`, `GetReceivables`, `GetCustomerPaymentHistory`, `GetLargestOrders`, `GetCustomerActivity`, `GetCustomerDetails` | Chat-report API and Go-side report logic |
| `go-clean-code-eccomerce/pkg/irrl/insights.go` | `GetBusinessSnapshot`, `GetIncomeByEquipment`, `GetFleetStatus`, `GetIdleEquipment`, `GetRentalReturns`, `GetRepairVsIncome`, `GetOrderBalanceBase`, `GetCustomerDetails`, `queryMaps` | Read-only SQL |
| `go-clean-code-eccomerce/pkg/irrl/repository.go` | `GetSubTransactions`, `GetRevenueTrend`, order status / damage analytics | Shared queries reused by reports |
| `go-clean-code-eccomerce/pkg/irrl/handler.go` | `MountRoutes` (calls `mountChatReports`), `respondWithData`, `respondWithError` | Route mounting and response envelope |
| `go-clean-code-eccomerce/pkg/config/config.go` | `ChatbotAPIKey` | Rental app setting for the shared key |
| `go-clean-code-eccomerce/pkg/model/dbstructs.go` | `OrderBalance`, `CustomerReceivable`, `CustomerActivity`, `CustomerDirectory`, `RevenueTrend`, … | Report response shapes |
| `go-clean-code-eccomerce/schema.sql`, `migration_product_code.sql` | — | Table definitions |


# Appendix B. Diagram Sources and References

Diagram sources (Mermaid) and rendered PNG files are stored next to this document in `ai-chatbot/docs/diagrams/`. They were rendered with Mermaid CLI 11.4.2. To regenerate after a change: `npx @mermaid-js/mermaid-cli -i 01_architecture.mmd -o 01_architecture.png -s 2`.

*Table: External references*

| Reference | Location |
|---|---|
| Anthropic Go SDK (v1.83.0) | github.com/anthropics/anthropic-sdk-go |
| Anthropic Messages API and tool use documentation | docs.anthropic.com |
| Sarvam AI speech-to-text and text-to-speech APIs | docs.sarvam.ai |
| Go net/http routing patterns (Go 1.22+) | pkg.go.dev/net/http#ServeMux |
| Echo web framework v4 (rental app) | echo.labstack.com |
| Mermaid diagram syntax | mermaid.js.org |
