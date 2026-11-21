# AI Chatbot: Startup and Voice Request Flow

This document traces the `ai-chatbot` service from process start to the moment a spoken answer goes back to the client. It covers two services:

- **ai-chatbot** (`ai-chatbot/`): Go `net/http` service. Takes voice, calls Sarvam AI for speech-to-text and text-to-speech, and calls Claude to answer the question.
- **rental app** (`go-clean-code-eccomerce/`): Echo-based Go backend that owns the PostgreSQL database. It exposes the read-only report endpoints that the chatbot's tools call.

The chatbot never touches the database. Every number in an answer comes from a rental-app HTTP endpoint.

---

## 1. Files involved

| File | Role |
|---|---|
| `ai-chatbot/cmd/server/main.go` | Entry point: loads config, wires clients, starts the HTTP server |
| `ai-chatbot/internal/config/config.go` | Loads `.env` and environment variables into `Config` |
| `ai-chatbot/internal/api/handler.go` | HTTP routes (`/ai/irrl/transcribe`, `/ai/health`), CORS, the request pipeline |
| `ai-chatbot/internal/sarvam/sarvam.go` | Sarvam speech-to-text (`saaras:v4`) and text-to-speech (`bulbul:v3`) |
| `ai-chatbot/internal/chat/chat.go` | `Bot`: Claude model, system prompt, the 14 tools, the tool loop |
| `ai-chatbot/internal/backend/client.go` | HTTP client for the rental app's `/irrl/chat-reports/*` endpoints |
| `go-clean-code-eccomerce/pkg/boot/server.go` | Rental app Echo server; calls `MountRoutes` |
| `go-clean-code-eccomerce/pkg/irrl/handler.go` | `MountRoutes` (calls `mountChatReports`), response envelope helpers |
| `go-clean-code-eccomerce/pkg/irrl/chat_reports.go` | `mountChatReports`, key auth middleware, query parsing, service-layer report logic (Go-side aggregation) |
| `go-clean-code-eccomerce/pkg/irrl/insights.go` | Repository-layer SQL for the chat reports (`GetBusinessSnapshot`, `GetFleetStatus`, ...) and the generic `queryMaps` row-to-map helper |
| `go-clean-code-eccomerce/pkg/irrl/repository.go` / `service.go` | Interfaces, plus pre-existing queries reused by three reports (`GetRevenueTrend`, `GetOrderStatusSummary`, `GetCustomerDamageAnalytics`) and `GetSubTransactions` (invoice amounts) |

---

## 2. Startup sequence (`cmd/server/main.go`)

### 2.1 Load configuration

`config.Load(".env")`:

1. `loadEnv` reads `KEY=VALUE` lines from `.env`. It skips blank lines and `#` comments, strips a leading `export ` and surrounding quotes, and **only sets variables that are not already set** in the real environment. Container or systemd variables therefore win over the file.
2. It builds `Config`:

| Field | Env var | Default | Required |
|---|---|---|---|
| `BackendURL` | `BACKEND_URL` | `http://localhost:5080` | no |
| `BackendAPIKey` | `BACKEND_API_KEY` | none | **yes** |
| `Host` | `HOST` | `0.0.0.0` | no |
| `Port` | `SERVER_PORT` | `5090` | no |
| `AllowedOrigin` | `ALLOWED_ORIGIN` | `*` | no |
| `SarvamAPIKey` | `SARVAM_API_KEY` | none | **yes** |
| `AnthropicAPIKey` | `ANTHROPIC_API_KEY` | none | **yes** |

3. If any required key is missing, `Load` returns an error and `main` exits with `log.Fatal`.

`BACKEND_API_KEY` must equal the rental app's `CHATBOT_API_KEY`. `BACKEND_URL` must end in `/api` (see section 7).

### 2.2 Create the backend client and ping the rental app

```go
reports := backend.NewClient(cfg.BackendURL, cfg.BackendAPIKey)
```

- Trailing `/` is trimmed from the base URL. The HTTP client has a 30-second timeout.
- `reports.Ping(ctx)` with a 10-second context calls the `order-status-summary` report.
- **A failed ping is not fatal.** It only logs a warning, because the rental app may start after the chatbot. `/ai/health` reports the connection state later.

### 2.3 Create the Claude bot

```go
bot, err := chat.New(cfg.AnthropicAPIKey, reports)
```

`chat.New`:

1. Creates the Anthropic client with the API key.
2. Stores the backend client on the `Bot`.
3. Calls `bot.buildTools()` once and keeps the result in `bot.tools`.

#### What `buildTools` does

It **does not call the backend**. It builds 14 tool definitions for Claude. Each tool is made by:

```go
newReportTool(b, toolName, reportName, description, paramsFunc)
```

- `toolName` and `description`: what Claude sees.
- Input type `T` (a Go struct such as `periodInput`): the SDK generates the tool's JSON input schema from its `json` and `jsonschema` tags (required fields, enums, descriptions).
- `reportName`: the backend endpoint path segment.
- `paramsFunc`: turns the typed input into URL query parameters.

`newReportTool` calls `toolrunner.NewBetaToolFromJSONSchema` with a handler closure. That closure holds the backend call and only runs when Claude asks for the tool:

```go
data, err := b.reports.Report(ctx, report, params(in))
log.Printf("chat tool %s input=%+v err=%v", name, in, err)
return text block containing truncateRows(data)
```

If any tool fails to build, `chat.New` returns an error and `main` exits.

#### The 14 tools

| Claude tool | Backend report (`/irrl/chat-reports/...`) | Input | Query params |
|---|---|---|---|
| `business_snapshot` | `snapshot` | `from`, `to` (YYYY-MM-DD) | `from`, `to` |
| `income_by_equipment` | `income-by-equipment` | `from`, `to`, `order` (highest/lowest) | `from`, `to`, `order` |
| `fleet_status` | `fleet-status` | none | none |
| `idle_equipment` | `idle-equipment` | `days` | `days` |
| `receivables` | `receivables` | `min_age_days` | `min_age_days` |
| `customer_payment_history` | `customer-payment-history` | `name`, `limit` | `name`, `limit` |
| `largest_orders` | `largest-orders` | `limit` | `limit` |
| `rental_returns` | `rental-returns` | `days` | `days` |
| `customer_directory` | `customer-details` | `name`, `limit` | `name`, `limit` |
| `customer_activity` | `customer-activity` | `sort` (revenue/inactive) | `sort` |
| `repair_vs_income` | `repair-vs-income` | `from`, `to` | `from`, `to` |
| `revenue_trend` | `revenue-trend` | `period` (daily/weekly/monthly), `limit` | `period`, `limit` |
| `order_status_summary` | `order-status-summary` | none | none |
| `customer_damage_stats` | `customer-damage` | none | none |

Note: the tool name `customer_directory` maps to the report `customer-details`, and `customer_damage_stats` maps to `customer-damage`.

### 2.4 Create the HTTP handler and server

```go
handler := api.NewHandler(sarvam.NewClient(cfg.SarvamAPIKey), bot, reports)
```

- The Sarvam client has a 60-second HTTP timeout.
- `handler.Routes(cfg.AllowedOrigin)` registers:
  - `POST /ai/irrl/transcribe`: the voice pipeline
  - `GET /ai/health`: pings the rental app (5-second timeout), returns `{"status":"ok"}` or 503
- Everything is wrapped in `withCORS`: sets `Access-Control-Allow-Origin` to `ALLOWED_ORIGIN`, allows `GET, POST, OPTIONS` and the `Content-Type` header, caches preflight for 24 hours, answers `OPTIONS` with 204.

`http.Server` settings:

- `Addr`: `HOST:SERVER_PORT` (default `0.0.0.0:5090`)
- `ReadHeaderTimeout`: 10 seconds
- `WriteTimeout`: 3 minutes, because speech-to-text, the Claude tool loop and text-to-speech can take a while together

Then `ListenAndServe()`.

### 2.5 Rental app side at startup

In `go-clean-code-eccomerce`:

```
boot.NewServerHttp                         pkg/boot/server.go
  └─ irrlHandler.MountRoutes(engine)        pkg/irrl/handler.go
       └─ h.mountChatReports(engine)        pkg/irrl/handler.go (last line of MountRoutes)
```

`mountChatReports` (`pkg/irrl/chat_reports.go`):

- Creates the Echo group `/api/irrl/chat-reports`, protected by `chatbotKeyAuth`.
- Registers 14 `GET` routes, one per tool, each wrapped in `chatReport(...)` and calling a `h.service.GetXxx(...)` method.

`chatbotKeyAuth`:

- If `CHATBOT_API_KEY` is empty: returns **503** "chat reports are disabled".
- If the `X-Chatbot-Key` header doesn't match (constant-time compare): returns **401** "invalid chatbot key".

Section 4 covers each route and the code behind it in detail.

---

## 3. Voice request flow: `POST /ai/irrl/transcribe`

The client (the rental app's frontend) sends a `multipart/form-data` request with a file field named `audio`.

### 3.1 Receive the audio (`api.transcribe`)

1. The body is capped at **10 MB** (`http.MaxBytesReader`).
2. `r.FormFile("audio")` reads the file. If it's missing: **400** `{"error":"Audio file required"}`.
3. The whole file is read into memory. If the read fails: **400** `{"error":"Unable to read audio"}`.

### 3.2 Speech-to-text (Sarvam)

`h.sarvam.Transcribe(audio, filename)`:

- `POST https://api.sarvam.ai/speech-to-text`, multipart:
  - `file`: the audio
  - `model`: `saaras:v4`
  - `language_code`: `unknown` (Sarvam auto-detects the language)
- Header `api-subscription-key: <SARVAM_API_KEY>`
- Returns `{transcript, language_code}`, for example `{"transcript":"ഈ മാസത്തെ വരുമാനം എത്ര?","language_code":"ml-IN"}`.
- Non-200 from Sarvam, or a network error: the handler returns **502** `{"error":"speech-to-text: ..."}` and stops.

**The rest of this document covers what happens after the transcript arrives.**

### 3.3 Choose the reply language

```go
replyCode := result.LanguageCode
replyLanguage, ok := sarvam.SpeechLanguages[replyCode]
if !ok {
    replyCode, replyLanguage = "en-IN", "English"
}
```

`SpeechLanguages` lists the languages Sarvam TTS can speak:

| Code | Language |
|---|---|
| `en-IN` | English |
| `hi-IN` | Hindi |
| `ml-IN` | Malayalam |
| `ta-IN` | Tamil |
| `te-IN` | Telugu |
| `kn-IN` | Kannada |
| `bn-IN` | Bengali |
| `gu-IN` | Gujarati |
| `mr-IN` | Marathi |
| `od-IN` | Odia |
| `pa-IN` | Punjabi |

If the detected language isn't in this list, the answer will be written and spoken in English.

The handler then starts building the response with `transcript`, `language_code` (what Sarvam detected), `reply_language_code` (what will be spoken) and `audio_mime: "audio/wav"`.

### 3.4 Answer the question with Claude (`bot.Answer`)

```go
answer, err := h.bot.Answer(r.Context(), result.Transcript, replyLanguage)
```

The request context is passed in, so if the client disconnects, the Claude calls and backend calls are cancelled.

#### 3.4.1 Build the user prompt

```go
today := time.Now().In(ist).Format("Monday, 2006-01-02")
prompt := "Today is <today>.\nWrite the answer in <replyLanguage>.\n\nQuestion: <transcript>"
```

- `ist` is a fixed UTC+5:30 zone, so the container doesn't need tzdata.
- The date lets Claude turn "this month" or "last week" into `from`/`to` dates for the tools.
- **Each request is independent.** There is no conversation history; every question starts a new Claude conversation.

#### 3.4.2 The system prompt (`chatSystemPrompt`)

It tells Claude:

- **Who it is:** voice assistant for the owner of a scaffolding and equipment rental business.
- **Business rules for the data:**
  - Rental income is earned per day, per unit, up to the planned end date.
  - Paid = advance + completed invoices. Owed = order amount minus paid.
  - Invoices have no payment date or due date, so "overdue payment" means money still owed on an order older than N days (default 30, via `receivables` with `min_age_days`).
  - The only recorded cost is repair cost, so "profit" can only mean rental income minus repair cost, and Claude must say so.
  - Not recorded at all: salaries, fuel, rent, cash or bank balance, equipment purchase price, maintenance schedules. Claude must say so and offer what the data can show instead.
- **How to answer:**
  - Use tools for every number and never guess. To compare periods, call a tool once per period.
  - Forecasts and advice must be based on tool trends and labelled as estimates.
  - Answer in the requested language and its own script, keeping customer names, order numbers and product codes as they appear in the data.
  - Amounts in rupees with Indian digit grouping (₹1,25,000).
  - Say equipment names and descriptions instead of spelling out product codes.
  - The output becomes speech: plain sentences, no markdown, lists, tables or emoji. Direct answer first. One or two sentences for simple questions, up to five for broad ones.

#### 3.4.3 Run the tool loop

```go
runner := b.client.Beta.Messages.NewToolRunner(b.tools, anthropic.BetaToolRunnerParams{
    BetaMessageNewParams: anthropic.BetaMessageNewParams{
        Model:        "claude-opus-5-5",
        MaxTokens:    16000,
        System:       chatSystemPrompt,
        OutputConfig: effort = medium,
        Fallbacks:    default,                         // server-side model fallback
        Betas:        server-side-fallback-2026-07-01,
        Messages:     [user: prompt],
    },
    MaxIterations: 8,
})
message, err := runner.RunToCompletion(ctx)
```

The SDK's tool runner then loops:

1. Sends the conversation and the 14 tool definitions to Claude.
2. If Claude's reply contains `tool_use` blocks, the runner:
   1. decodes each tool's JSON input into the tool's Go struct (for example `periodInput{From:"2026-10-01", To:"2026-10-25"}`),
   2. runs that tool's handler closure (step 3.4.4),
   3. appends the results as `tool_result` blocks and goes back to step 1.
3. When Claude replies with no tool calls, that final message is returned.
4. It stops after **at most 8 Claude calls** (`MaxIterations`).

Claude can ask for several tools in one turn. For example, "compare this month with last month" usually means two `business_snapshot` calls with different dates.

#### 3.4.4 One tool call: chatbot to rental app

Example: Claude calls `receivables` with `{"min_age_days": 30}`.

**Chatbot (`newReportTool` closure, then `backend.Client.Report`):**

1. `params(in)` produces `min_age_days=30`.
2. Builds the URL `BACKEND_URL + "/irrl/chat-reports/" + "receivables" + "?min_age_days=30"`.
3. Sends `GET` with header `X-Chatbot-Key: <BACKEND_API_KEY>`, using the request context and a 30-second client timeout.
4. Reads at most 4 MB of the response body.
5. Parses the envelope `{"msg": ..., "data": ...}`:
   - Body isn't JSON: error "rental app returned <status> with an unreadable body".
   - Status isn't 200: error "rental app returned <status>: <msg>".
   - Otherwise returns `data` as raw JSON.
6. Logs `chat tool receivables input={MinAgeDays:30} err=<nil>`.
7. `truncateRows(data)`: if `data` is a JSON array with more than 20 rows, it is replaced by `{"rows": first 20, "total_rows": N, "note": "only the first 20 rows are shown"}`. Otherwise the JSON goes through unchanged.
8. The text goes back to Claude as the tool result.

If the backend call fails, the handler returns the error and the tool runner hands it back to Claude as a failed tool result. Claude can then retry, try another tool or explain the problem.

**Rental app (`GET /api/irrl/chat-reports/receivables`):**

1. `chatbotKeyAuth` checks the key (503 or 401 on failure).
2. `chatReport` runs the route's function. Query parsing helpers:
   - `queryLimit`: `limit` must be 1 to 20; anything else becomes 20.
   - `queryDays`: negative or non-numeric becomes the route's default; capped at 3650.
   - `parsePeriod` (used by date-range reports): validates `YYYY-MM-DD`, makes `to` inclusive, and caps the end at tomorrow (IST), so a period running into the future only counts days so far.
3. `h.service.GetReceivables(30)` runs read-only SQL against PostgreSQL.
4. Response:
   - Success: **200** `{"msg":"success","data":[...]}`
   - Bad input (`reportInputError`): **400** `{"msg":"<reason>"}`
   - Other errors: **500** `{"msg":"<error>"}`

#### 3.4.5 Collect the final answer

After `RunToCompletion`:

- Error (API failure, cancelled context, iteration limit): returns `"chat failed: <err>"`.
- `stop_reason == "refusal"`: returns "the question was declined".
- Otherwise: joins all text blocks of the final message and trims whitespace. That string is the answer.

### 3.5 Handle a chat failure

If `Answer` returns an error, the handler logs `chat failed: ...` and returns **HTTP 200** with:

```json
{
  "transcript": "...",
  "language_code": "ml-IN",
  "reply_language_code": "ml-IN",
  "answer": "",
  "audio_base64": "",
  "audio_mime": "audio/wav",
  "error": "chat failed: ..."
}
```

The client still gets the transcript, so it can show what was heard.

### 3.6 Text-to-speech (Sarvam)

`h.sarvam.TextToSpeech(answer, replyCode)`:

1. Truncates the text to **2500 characters** (runes, so Indian scripts are cut safely). This is the `bulbul:v3` per-request limit.
2. `POST https://api.sarvam.ai/text-to-speech` with JSON `{"text": ..., "language_code": replyCode, "model": "bulbul:v3"}` and the `api-subscription-key` header.
3. Returns `audios[0]`, a base64-encoded WAV. An empty `audios` array is an error.

If TTS fails, the handler logs `text-to-speech failed: ...` and returns **HTTP 200** with `answer` filled in, `audio_base64` empty and `error` set. The client can still show the text answer.

### 3.7 Success response

**HTTP 200**, `Content-Type: application/json`:

```json
{
  "transcript": "ഈ മാസത്തെ വരുമാനം എത്ര?",
  "language_code": "ml-IN",
  "reply_language_code": "ml-IN",
  "answer": "ഈ മാസം ഇതുവരെ വാടക വരുമാനം ₹4,85,000 ആണ്...",
  "audio_base64": "UklGR...",
  "audio_mime": "audio/wav"
}
```

The client decodes `audio_base64` and plays it as `audio/wav`.

---

## 4. Rental app side: `mountChatReports`, `chat_reports.go` and `insights.go`

Every chatbot tool ends up here. The rental app follows a three-layer pattern: **handler → service → repository**.

```
GET /api/irrl/chat-reports/<report>
  │
  ├─ chatbotKeyAuth            (handler, chat_reports.go)  – checks X-Chatbot-Key
  ├─ chatReport(run)           (handler, chat_reports.go)  – parses query, maps errors to 400/500, wraps JSON
  ├─ h.service.GetXxx(...)     (service, chat_reports.go)  – validates periods, aggregates in Go where needed
  └─ s.repo.GetXxx(...)        (repository, insights.go)   – read-only SQL on PostgreSQL
```

### 4.1 `mountChatReports` (handler layer, `chat_reports.go`)

Called once at startup, from the last line of `Handler.MountRoutes`. It:

1. Creates the Echo group `/api/irrl/chat-reports` with the `chatbotKeyAuth` middleware. This group is separate from the app's normal user-facing API group, so the chatbot uses only the shared key, not user login.
2. Registers 14 `GET` routes. Each route is one line: a small function that reads query parameters and calls a service method, wrapped in `chatReport`.

**`chatbotKeyAuth(next)`**
- Reads `CHATBOT_API_KEY` from the app config (`h.cnf.ChatbotAPIKey`).
- Empty key → **503** `{"msg":"chat reports are disabled: CHATBOT_API_KEY is not set"}`. An unset key turns the feature off rather than leaving it open.
- `subtle.ConstantTimeCompare` of the `X-Chatbot-Key` header against the key. A mismatch → **401** `{"msg":"invalid chatbot key"}`. Constant-time comparison prevents timing attacks that guess the key byte by byte.

**`chatReport(run)`** wraps every route:
- Calls `run(c)`.
- Error that is a `reportInputError` (bad user input, e.g. a malformed date) → **400** `{"msg": "<reason>"}`. Claude sees this message and can fix its input.
- Any other error → **500** `{"msg": "<error>"}`.
- Success → **200** `{"msg":"success","data": <result>}` via `respondWithData`.

**Query helpers:**

| Helper | Behaviour |
|---|---|
| `queryLimit(c)` | Reads `limit`. Missing, non-numeric, ≤ 0 or > 20 → **20**. |
| `queryDays(c, name, fallback)` | Reads `name`. Missing, non-numeric or negative → `fallback`. Capped at 3650 (10 years). |
| `parsePeriod(from, to)` | Validates both as `YYYY-MM-DD` (else 400). Turns the inclusive range into half-open `[from, to+1)`. Caps the end at **tomorrow in IST**, so a period that runs into the future only counts days up to today. A period with no days up to today → 400. |
| `todayIST()` / `daysSince(t)` | Today's date in IST and whole calendar days since a date; used for order ages. |

**Route table:**

| Route | Handler reads | Service method | Where the logic lives |
|---|---|---|---|
| `/snapshot` | `from`, `to` | `GetBusinessSnapshot` | SQL in `insights.go` + Go-side owed totals |
| `/income-by-equipment` | `from`, `to`, `order=lowest` → ascending | `GetIncomeByEquipment` | SQL in `insights.go` |
| `/fleet-status` | none | `GetFleetStatus` | SQL in `insights.go` |
| `/idle-equipment` | `days` (default 30) | `GetIdleEquipment` | SQL in `insights.go` |
| `/receivables` | `min_age_days` (default 0) | `GetReceivables` | Go, from `orderBalances` |
| `/customer-payment-history` | `name`, `limit` | `GetCustomerPaymentHistory` | Go, from `orderBalances` |
| `/largest-orders` | `limit` | `GetLargestOrders` | Go, from `orderBalances` |
| `/rental-returns` | `days` (default 0) | `GetRentalReturns` | SQL in `insights.go` |
| `/customer-activity` | `sort` | `GetCustomerActivity` | Go, from `orderBalances` |
| `/repair-vs-income` | `from`, `to` | `GetRepairVsIncome` | SQL in `insights.go` |
| `/revenue-trend` | `period`, `limit` | `GetRevenueTrend` | Pre-existing query in `repository.go` |
| `/order-status-summary` | none | `GetOrderStatusSummary` | Pre-existing query in `repository.go` |
| `/customer-damage` | none | `GetCustomerDamageAnalytics` | Pre-existing query in `repository.go` |
| `/customer-details` | `name`, `limit` | `GetCustomerDetails` | SQL in `insights.go` |

### 4.2 Service layer (`chat_reports.go`)

**Period reports** (`GetBusinessSnapshot`, `GetIncomeByEquipment`, `GetRepairVsIncome`) run `parsePeriod` first, then call the repository with the half-open range.

**`orderBalances()`** is the core of every money-owed figure:

1. `repo.GetOrderBalanceBase()` (insights.go): every order whose status is not `DELETED` or `RESERVED`, with its amount, advance and customer.
2. `repo.GetSubTransactions("")` (repository.go): every invoice. The invoice amount is recomputed live as `daily_amount × days(from_date, to_date)` (falls back to the stored `amount` for old rows without `daily_amount`). This is the same rule the app's own invoice screens use.
3. Per order: `InvoicesPaid` = sum of `COMPLETED` invoices, `InvoicesPending` = sum of `PENDING` invoices.
4. `Owed = OrderAmount − AdvanceAmount − InvoicesPaid`, never below 0.
5. `PlacedOn` (DD-MM-YYYY) and `AgeDays` (days since placed, IST).

Payments are calculated in Go rather than in SQL because the invoice amount is computed at read time in Go. Re-implementing it in SQL would let the chatbot's figures drift from the app's screens.

**Service methods built on `orderBalances`:**

| Method | What it does |
|---|---|
| `GetBusinessSnapshot` | Merges the SQL snapshot row with `period_from`, `period_to`, `total_owed_by_customers_now` (sum of positive `Owed`) and `customers_owing_now` (distinct customers with `Owed > 0`). Returns one object, not an array. |
| `GetReceivables(minAgeDays)` | Keeps orders with `Owed > 0` and `AgeDays ≥ minAgeDays`, groups by customer: orders with balance, owed, pending invoice amount, oldest unpaid order age. Sorted by owed, highest first, with an `ALL CUSTOMERS` total row first. |
| `GetCustomerPaymentHistory(name, limit)` | `name` required (else 400). Case-insensitive substring match on customer name or short name. Newest orders first (undated last), cut to `limit`. |
| `GetLargestOrders(limit)` | All orders sorted by order amount, highest first, cut to `limit`. |
| `GetCustomerActivity(sort)` | Per customer: order count, lifetime revenue (sum of order amounts), owed, last order date, days since last order. `sort=inactive` → longest since last order first; otherwise highest revenue first. Only customers with at least one live order appear. |
| `GetCustomerDetails(search, limit)` | Trims the search and passes it to the repository. |

`GetFleetStatus`, `GetIdleEquipment` and `GetRentalReturns` pass straight through to the repository.

### 4.3 `insights.go` (repository layer)

The file header states its rules:

- **Read-only.** It only reads values the app stores when orders and items change.
- **Anything computed at read time (invoice amounts) is applied in Go** (`chat_reports.go`), not here, so reports cannot drift from the app.
- **Rows as maps.** Most functions return `[]map[string]interface{}` via `queryMaps`, so a report needs no Go struct: column names become JSON keys.
- **Date ranges are half-open `[from, to)`** strings; `parsePeriod` already made `to` exclusive.

#### Shared SQL building blocks

**`rentedDaysSQL`**: how many days delivery item `di` was out on rent inside `[$1, $2)`:

```
GREATEST(0,
  LEAST($2,                                      -- period end
        GREATEST(placed_at + 1,                  -- at least 1 day once placed
                 LEAST(COALESCE(returned_at, today + 1), today + 1)))
  - GREATEST($1, placed_at))                     -- period start or placement, whichever is later
```

- Rent starts on the day the item was placed.
- It stops at `di.returned_at`, which here is the **planned end date** (rent stops accruing there, matching the nightly billing job).
- It never counts past today.
- Minimum one day once placed; zero if the rental doesn't overlap the period.

**`incomeByProductCTE`**: two CTEs reused by two reports:
- `income`: per `product_code`, `SUM(rent_amount × rented days)` as `income` and `SUM(rented days)` as `rented_unit_days`, over delivery items and orders that aren't `DELETED`/`RESERVED` and have been placed.
- `fleet`: per `product_code`, the item name, `units_owned` (all units except `EXPIRED`), `currently_damaged`, `currently_repairing`.

#### Functions

| Function | Tables | What it returns |
|---|---|---|
| `GetBusinessSnapshot(from, to)` | `delivery_items`, `delivery_chelan`, `repair_history`, `items` | One row of sub-selects. **Period:** `rental_income_earned` (rent × rented days in the period), `orders_placed`, `orders_placed_value` (sum of `generated_amount`), `advances_received`, `cancelled_orders` and `cancelled_orders_value` (by `declined_at`, see gotcha 7), `repair_events`, `repair_cost`. **Now:** `units_on_rent_now`, `units_available_now`, `units_overdue_for_return_now` (open items on open orders whose end date has passed). |
| `GetIncomeByEquipment(from, to, ascending)` | CTEs above | Per product: units owned, rental income, rented unit-days, `utilization_pct = rented_unit_days ÷ (units_owned × days in period) × 100`. Products with no income are included (LEFT JOIN). Sorted by income DESC or ASC. |
| `GetFleetStatus()` | `items` | Per product, unit counts by `category`: AVAILABLE, RENTED, RESERVED, SITE (`at_site`), DAMAGED, REPAIRING, BLOCKED, EXPIRED (`worn_out`), plus `utilization_now_pct` = rented ÷ non-expired. `GROUPING SETS` adds an `ALL PRODUCTS` total row, sorted first. |
| `GetIdleEquipment(minDays)` | `items`, `delivery_items` | Per product: AVAILABLE units whose last rental (`MAX(placed_at)`) is older than `minDays` days or that were never rented. Returns `idle_units`, `never_rented_units`, `oldest_last_rented`, `max_days_idle_of_rented_units`. Most idle units first. |
| `GetRentalReturns(dueWithinDays)` | `delivery_items`, `delivery_chelan`, `customer`, `items` | Open items (item and order not completed/returned/deleted/reserved/blocked) whose end date ≤ today + N. Grouped by customer, order, product and due date: units, `due_date`, `days_overdue` (negative = not due yet), `daily_rent`, `unbilled_rent_for_overdue_days` = daily rent × days overdue. Earliest due first. |
| `GetRepairVsIncome(from, to)` | CTEs above + `repair_history` | Per product with repairs in the period or units damaged/repairing now: repair events, units repaired, repair cost, rental income, `repair_cost_pct_of_income`, currently damaged/repairing. Highest repair cost first. |
| `GetOrderBalanceBase()` | `delivery_chelan`, `customer` | Typed `[]model.OrderBalance`: every non-deleted, non-reserved order with amount, advance, status, placed date and customer. The input to `orderBalances()`. |
| `GetCustomerDetails(search, limit)` | `customer` | Typed `model.CustomerDirectory`. Uses `customerFilter`: not `DELETED`, and `search` empty or found (case-insensitive) in name, short name or phone. Query 1 counts by `type` (empty → `unspecified`) and sums `TotalCustomers`. Query 2 lists the first `limit` alphabetically with full contact and GST details. `Shown` = number listed. |
| `queryMaps(query, args...)` | any | Runs a parameterised query and turns each row into `column → value`. `[]byte` values (Postgres `numeric` and some text columns come back this way from `lib/pq`) are converted to strings so JSON stays readable. Always returns a non-nil slice, so empty results are `[]`, not `null`. |

All queries use `$1`, `$2` placeholders, so query values are never pasted into SQL. The only string spliced in is `ORDER BY ... ASC/DESC`, chosen from a fixed pair in Go.

#### Reports reused from `repository.go`

| Report | Query |
|---|---|
| `GetRevenueTrend(period, limit)` | `SUM(generated_amount)` and order count per day / week / month of `placed_at`, for orders not `DELETED`/`RESERVED`. Newest first. |
| `GetOrderStatusSummary()` | `COUNT(*)` per `delivery_chelan.status`, all statuses including `DELETED`. |
| `GetCustomerDamageAnalytics()` | Count of `repair_history` rows per customer, via the delivery item that was damaged. Repairs that can't be linked to a customer are grouped as `Unknown`. |

### 4.4 Example: what Claude receives

`receivables?min_age_days=30` returns roughly:

```json
{"msg":"success","data":[
  {"customer_name":"ALL CUSTOMERS","orders_with_balance":12,"owed":482000,"pending_invoice_amount":96000,"oldest_unpaid_order_days":143},
  {"customer_name":"<customer>","orders_with_balance":3,"owed":150000,"pending_invoice_amount":40000,"oldest_unpaid_order_days":97}
]}
```

(Field names are the JSON tags of `model.CustomerReceivable`; the numbers are illustrative.) The chatbot client strips the envelope, `truncateRows` keeps the first 20 rows, and the JSON text becomes the tool result.

---

## 5. Sequence diagram

```mermaid
sequenceDiagram
    participant U as Client (browser)
    participant H as ai-chatbot api.transcribe
    participant S as Sarvam AI
    participant B as chat.Bot (ToolRunner)
    participant C as Claude API
    participant R as Rental app /api/irrl/chat-reports
    participant DB as PostgreSQL

    U->>H: POST /ai/irrl/transcribe (multipart audio)
    H->>S: speech-to-text (saaras:v4, language unknown)
    S-->>H: transcript + language_code
    H->>H: pick reply language (fallback en-IN)
    H->>B: Answer(ctx, transcript, replyLanguage)
    loop up to 8 Claude calls
        B->>C: messages + 14 tools
        C-->>B: tool_use (e.g. receivables {min_age_days:30})
        B->>R: GET /irrl/chat-reports/receivables?min_age_days=30 (X-Chatbot-Key)
        R->>DB: read-only SQL
        DB-->>R: rows
        R-->>B: {"msg":"success","data":[...]}
        B->>B: truncateRows (max 20)
        B->>C: tool_result
    end
    C-->>B: final text answer
    B-->>H: answer
    H->>S: text-to-speech (bulbul:v3, replyCode)
    S-->>H: base64 WAV
    H-->>U: JSON {transcript, answer, audio_base64, ...}
```

---

## 6. Timeouts and limits

| Limit | Value | Where |
|---|---|---|
| Upload size | 10 MB | `api.maxUploadBytes` |
| Server header read | 10 s | `main.go` `ReadHeaderTimeout` |
| Whole response write | 3 min | `main.go` `WriteTimeout` |
| Sarvam HTTP call | 60 s each | `sarvam.NewClient` |
| Rental app HTTP call | 30 s each | `backend.NewClient` |
| Rental app response body | 4 MB | `backend.Client.Report` |
| Startup ping | 10 s | `main.go` |
| Health ping | 5 s | `api.health` |
| Claude calls per question | 8 | `MaxIterations` |
| Claude output tokens | 16,000 | `MaxTokens` |
| Rows per tool result | 20 | `chatMaxRows` / `chatReportMaxRows` |
| TTS text length | 2,500 chars | `sarvam.ttsMaxChars` |

Note: the Sarvam requests are created with `http.NewRequest`, not `NewRequestWithContext`, so a client disconnect doesn't cancel them. Only the HTTP client timeout applies.

---

## 7. Gotchas

1. **`BACKEND_URL` must end in `/api`.** The chatbot appends `/irrl/chat-reports/<name>`, but the rental app mounts the routes at `/api/irrl/chat-reports`. The `.env.example` value `http://localhost:5080` doesn't include `/api`, so copying it unchanged gives 404s on every tool call.
2. **Shared key.** `BACKEND_API_KEY` (chatbot) must equal `CHATBOT_API_KEY` (rental app). If the rental app's key is empty, all report routes return 503.
3. **Chat and TTS errors return HTTP 200.** Clients must check the `error` field, not only the status code. Only bad uploads (400) and speech-to-text failures (502) return non-200.
4. **No memory between questions.** Follow-ups like "and last month?" have no context from the previous question.
5. **Unsupported spoken language falls back to English** for both the written and spoken answer.
6. **The `/ai` prefix** on chatbot routes suggests a reverse proxy sends `/ai/*` to this service.
7. **"Cancelled orders" in the snapshot actually counts completed orders.** `GetBusinessSnapshot` counts `cancelled_orders` by `delivery_chelan.declined_at`, but the only code that sets `declined_at` (`service.go`, order status update) sets it when the order is marked **`COMPLETED`**. Claude will report completed orders as cancelled.
8. **Every order not `DELETED`/`RESERVED` counts as live**, including completed ones. That is correct for "owed" (a completed order can still be unpaid), but `orders_placed` and `revenue_trend` also include them, and there is no separate cancelled status filtered out.
9. **`revenue_trend` default limit.** `GetRevenueTrend` defaults to 12 periods when `limit` ≤ 0, but `queryLimit` turns a missing limit into 20 before it gets there, so the chatbot always gets 20 when Claude omits `limit`.
10. **`revenue_trend` weekly may fail in PostgreSQL** (not verified against a database): it groups by `TO_CHAR(DATE_TRUNC('week', placed_at), ...)` but orders by `DATE_TRUNC('week', placed_at)`, which is not a grouped expression. PostgreSQL normally rejects this with "must appear in the GROUP BY clause". Test `?period=weekly` once.
11. **`order_status_summary` includes `DELETED` orders**, unlike every other report.
12. **Each order-balance report reloads all orders and all invoices.** `receivables`, `customer_payment_history`, `largest_orders`, `customer_activity` and `snapshot` each call `orderBalances()`, which reads the full `delivery_chelan` and `transaction` tables. Fine at current size; a broad question that calls several of these repeats the work.

---

## 8. Error map

| Stage | Failure | HTTP status | Response |
|---|---|---|---|
| Upload | no `audio` field / too large | 400 | `{"error":"Audio file required"}` |
| Upload | read error | 400 | `{"error":"Unable to read audio"}` |
| Speech-to-text | Sarvam error / timeout | 502 | `{"error":"speech-to-text: ..."}` |
| Claude | API error, iteration limit, cancelled | 200 | full response with `error: "chat failed: ..."`, empty answer |
| Claude | refusal | 200 | `error: "the question was declined"` |
| Tool call | backend 4xx/5xx/unreachable | (internal) | returned to Claude as a failed tool result; the loop continues |
| Text-to-speech | Sarvam error / no audio | 200 | answer present, `audio_base64` empty, `error: "text-to-speech: ..."` |
| Health | rental app unreachable | 503 | `{"error":"..."}` |
