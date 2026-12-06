# ai-chatbot

Multilingual voice assistant for several apps. The user speaks or types a question in
Malayalam, Hindi, English or another Indian language, and gets the answer back as text and as
speech in the same language.

Each app is defined in `config/apps.json` and is picked by the `{app}` segment of the URL.
An app's tools are its backend endpoints (live data and workflow actions) and lookups in its
RAG service (documents). On `chat`, Claude reads the question, picks the tools it needs (one,
several, or none when it should ask for clarification), calls them and combines the results
into one answer. The orchestrator (`internal/chat`) knows nothing about HTTP or audio, so
future channels can reuse it.

- `irrl`: the rental app's reports.
- `bamboo`: BambooLoops knowledge, through its RAG service.

```
audio ─► Sarvam speech-to-text (detects language) ─┐
text  ─► Sarvam language detection ────────────────┤
                                                   ▼
         Sarvam translate: question → English
      ─► answer in English (Claude picks and calls the app's backend and RAG tools)
      ─► Sarvam translate: answer → the user's language
      ─► Sarvam text-to-speech in that language
```

The chatbot has no database access. For `irrl`, every figure comes from the rental app
(`go-clean-code-eccomerce`) through its read-only `/irrl/chat-reports/*` endpoints, so the
app's own business rules (order totals, invoice amounts, statuses) always apply. When a rule
changes in the rental app, the chatbot picks it up without any change here.

## Run

```bash
cp .env.example .env      # fill in the rental app URL and the API keys
go build -o ai-chatbot ./cmd/server
./ai-chatbot
```

On a small server (1–2 GB RAM) the Anthropic SDK can run the compiler out of memory. Either
add swap, build with `go build -p 1 ...`, or build on another machine and copy the binary:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ai-chatbot ./cmd/server
```

The binary needs `.env` (or the same variables in the environment) and the `config/` folder
next to it. `APPS_CONFIG` points elsewhere if needed.

`BACKEND_API_KEY` must equal `CHATBOT_API_KEY` in the rental app's `pkg/config/.env`; the
rental app rejects report requests without it, and disables the reports when it is unset.

## API

Every route starts with `API_PREFIX` (default `/ai`; the deployment uses `/irrl/ai`).

| Route | Answers with |
|---|---|
| `POST {prefix}/{app}/chat` | Claude + all the app's tools; spoken reply optional. Use this for new clients, e.g. `/irrl/ai/irrl/chat` |
| `POST {prefix}/{app}/transcribetask` | the same, always spoken, original response shape (existing clients) |
| `POST {prefix}/{app}/transcriberag` | the app's `rag` service directly, no Claude, always spoken, e.g. `/irrl/ai/bamboo/transcriberag` |
| `POST {prefix}/{app}/rtc/offer` | opens a WebRTC voice/text session with the app's assistant (see [WebRTC](#webrtc)) |
| `POST {prefix}/{app}/rtc/rag/offer` | the same session, answered from the app's `rag` service directly, no Claude (the call version of `transcriberag`) |
| `DELETE {prefix}/rtc/sessions/{id}` | closes a WebRTC session |
| `GET {prefix}/health` | checks each app's task backend |
| `POST`, `GET {prefix}/appointments`, `GET`, `DELETE {prefix}/appointments/{id}` | book, list and cancel calls from an agent to a user (see [Booked calls](#booked-calls)); only with `DATABASE_URL` |

An unknown app, or an app without the `task` or `rag` section the route needs, gets a 404.

The question routes (`chat`, `transcribetask`, `transcriberag`) accept the question in any of these forms (max 10 MB):

- multipart form with the recording in field `audio`
- multipart or URL-encoded form with typed text in field `text`
- JSON body `{"text": "..."}`

On `chat`, `speak` (JSON `"speak": true` or form field `speak=true`) asks for a spoken
reply. Without it, a spoken question gets a spoken reply and a typed one gets text only.

Typed text can be in any language; Sarvam detects it. Every question, spoken or typed, is
translated to English, answered in English, and the answer is translated back to the user's
language (English if Sarvam can't voice it). `question_english` and `answer_english` in the
response show the English sides. For typed text, `transcript` is the text as sent.

```json
{
  "transcript": "ഏറ്റവും കൂടുതൽ ഓർഡർ ചെയ്ത ഉപഭോക്താവ് ആരാണ്?",
  "language_code": "ml-IN",
  "reply_language_code": "ml-IN",
  "answer": "…",
  "audio_base64": "UklGRi…",
  "audio_mime": "audio/wav"
}
```

Play it in the browser with `new Audio(\`data:${r.audio_mime};base64,${r.audio_base64}\`).play()`.
If a later step fails, the fields that did complete are still returned, plus `error`.

`chat` returns the same fields (audio only when spoken) plus how it answered:

```json
{
  "answer": "…",
  "intent": "combined",
  "tools_used": [
    {"name": "fleet_status", "source": "backend", "input": {}, "ok": true, "duration_ms": 41},
    {"name": "search_knowledge", "source": "rag", "input": {"query": "…"}, "ok": true, "duration_ms": 2310}
  ]
}
```

`intent` is derived from the tools called: `knowledge` (RAG only), `live_data` (backend reads
only), `combined` (both), `action` (a backend call other than GET) or `none` (no tool: a direct
reply or a clarifying question). Failed calls are listed with `"ok": false` and `error`.

`GET {prefix}/health` calls each task backend's `health_endpoint` and returns
`{"status": "ok", "apps": {"irrl": "ok"}}`, or a 503 with `"status": "unavailable"` and the
error per app. Apps without a `health_endpoint` show `"not checked"`.

## WebRTC

A client can hold a live conversation instead of posting one question at a time: it speaks
into the microphone and hears the answer, or types on a data channel. Every client gets its
own session (own peer connection, audio, utterance detection and question queue), so many
clients can talk at once without seeing each other's turns. Each turn goes through the same
pipeline as `chat`: Sarvam speech-to-text, translation, Claude with the app's tools,
translation back, Sarvam text-to-speech. A session is one conversation: Claude sees the
earlier exchanges (the last 10), so follow-up questions work.

**Connect.** Create an `RTCPeerConnection`, add the microphone track (optional) and a data
channel, wait for ICE gathering to finish, then post the offer. The answer has all the
server's candidates, so no further signaling is needed.

```
POST {prefix}/{app}/rtc/offer   {"type": "offer", "sdp": "v=0...", "user": {"id": "alice", "name": "Alice Johnson"}}
→ 200 {"session_id": "9f1c…", "type": "answer", "sdp": "v=0..."}
```

`user` is optional. It labels the session in the logs and in the `ready` event, and it is
not checked. Once connected, the assistant greets the caller with `WEBRTC_GREETING`.

**RAG calls.** To answer straight from the app's RAG service, as `transcriberag` does
(no Claude, and the app needs no `task` section), post the same offer to the RAG route.
Everything else is the same: the session, events, greeting and audio.

```
POST {prefix}/{app}/rtc/rag/offer   (same body and response as rtc/offer)
```

The RAG service sees one question at a time, so each question must stand on its own. A
follow-up like "and the fee?" is sent as it is, without the earlier exchanges. Answers
have `intent` `knowledge` and no `tools_used`. Calls through `rtc/offer` keep the history.

400 for a bad offer, 404 for an unknown app or one without a `task` section (`rag` section
for `rtc/rag/offer`), 503 when
`WEBRTC_MAX_SESSIONS` are open. Closing the peer connection ends the session (detected
within ~30 s); `DELETE {prefix}/rtc/sessions/{id}` ends it at once. A session whose client
never connects is closed after 30 s.

**Audio** is G.711 μ-law (PCMU, 8 kHz) both ways; every browser supports it and it needs no
cgo. The server detects the end of each utterance (a 0.7 s pause) and answers it.

**Interrupting (barge-in).** Callers never have to wait for the assistant to finish. If
they start speaking while it is thinking or talking, it stops at once (`interrupted`) and
answers the new question. A typed question does the same. Some details:

- If the caller only paused, and the assistant was still working on that question, the
  new speech is joined to it, so it hears the whole question.
- An interruption needs 0.3 s of speech, so a cough or a click does not count.
- While the assistant is talking, the speech must also be louder than the echo of its own
  voice that the browser's echo canceller lets through.

**No dead air.** Looking up an answer can take a few seconds. When it isn't ready
`WEBRTC_FILLER_MS` (0.8 s) after the question was heard, the assistant says a short filler
in the caller's language ("One moment, let me check that.", varied from one question to
the next), then "Thanks for waiting, I'm still working on it." and "Almost there, just a
moment more." 6 s apart while it still waits. The answer follows right after. Fillers are
translated and voiced once per language and kept, so after the first they play at once.
Speaking up stops a filler like any reply. Typed questions with a written reply get none.

Callers on a loudspeaker without echo cancellation may interrupt it with its own voice.
For them, set `WEBRTC_BARGE_IN=false`: the microphone is then ignored while the assistant
is busy, and typed questions wait their turn.

**Data channel messages**, JSON text:

| From | Message |
|---|---|
| client | `{"type": "text", "text": "…", "speak": false}`: a typed question; `speak` as on `chat` |
| client | `{"type": "interrupt"}`: stop the answer being prepared or spoken (speaking up or typing does it too) |
| server | `{"type": "ready", "session_id": "…", "user": "Alice Johnson (alice)", "app": "irrl", "audio": true}` |
| server | `{"type": "greeting", "text": "…"}`: the opening words, also spoken |
| server | `{"type": "state", "state": "listening"}`: also `hearing`, `thinking`, `speaking` |
| server | `{"type": "transcript", "text": "…", "language_code": "ml-IN"}`: what was heard or typed |
| server | `{"type": "filler", "text": "…"}`: said while the answer is prepared ("One moment, let me check that.") |
| server | `{"type": "answer", …}`: the `chat` response fields, without the audio (it plays on the track) |
| server | `{"type": "interrupted"}`: the answer being prepared or spoken was stopped, by `interrupt` or by the caller asking again |
| server | `{"type": "error", "error": "…"}`: the turn failed; the session stays open |

`../ai-call-web` is the browser app for these calls: hard-coded users, one call per tab,
the conversation on screen. `examples/webrtc-client.html` is a bare test client: open it in a browser, set the server URL
and connect. Each tab is a separate session.

**Deployment.** Media goes over UDP straight to the service, not through the HTTP proxy:

| Setting | Meaning |
|---|---|
| `WEBRTC_ENABLED` | `false` leaves the rtc routes out (default `true`) |
| `WEBRTC_MAX_SESSIONS` | concurrent sessions (default 50, `0` no limit) |
| `WEBRTC_GREETING` | spoken when a call connects (default `Hello! How can I help you?`; set it empty for none) |
| `WEBRTC_BARGE_IN` | `true` (default): callers can interrupt by speaking up or typing; `false`: they wait until the assistant has finished |
| `WEBRTC_FILLER_MS` | when an answer isn't ready this many milliseconds after the question was heard, the caller hears a filler such as "One moment, let me check that." (default `800`; `0`: silence until the answer) |
| `WEBRTC_UDP_PORT_MIN`, `WEBRTC_UDP_PORT_MAX` | media port range to open in the firewall, e.g. `40000`-`40199` (default: any port) |
| `WEBRTC_PUBLIC_IP` | the public address to advertise when the server has a private one (cloud VM, 1:1 NAT) |
| `WEBRTC_ICE_SERVERS` | comma-separated STUN/TURN URLs for the server side, e.g. `turn:turn.example.com:3478` |
| `WEBRTC_ICE_USERNAME`, `WEBRTC_ICE_CREDENTIAL` | credentials for the TURN URLs |

In Docker, publish the UDP range (`-p 40000-40199:40000-40199/udp`) or use host networking.
Clients behind strict firewalls that block UDP need a TURN server (e.g. coturn) in their own
`iceServers`.

### Calls from WebCall

Each agent (app) can also be a user of a WebCall server (the browser-to-browser calling
app). Set `WEBCALL_URL`, and every app with a `webcall` section in `config/apps.json` signs
in with its own **company** account. Each agent then appears in everyone's directory under
its own name ("Rental Assistant", "BambooLoops Assistant", "Front Desk") and takes up to
`COMPANY_MAX_CALLS` calls at once. Callers use the WebCall app as usual; nothing changes on
the browser side. The agents also place calls: see [Booked calls](#booked-calls).

```
caller ──call:invite──► WebCall hub ──call:incoming──► ai-chatbot  (accepts at once)
caller ◄──call:accepted── hub ◄──────call:accept───────┘
caller ──signal{offer}, candidates──► hub ──► ai-chatbot: new rtc session for this call
caller ◄──signal{answer}, candidates── hub ◄── ai-chatbot
          ═══════ voice: caller ⇄ ai-chatbot (PCMU over WebRTC) ═══════
```

Each call is its own session and its own **conversation**. The agent greets the caller
(the app's `greeting`, else `WEBCALL_GREETING`), then answers each question the caller
speaks, using the same pipeline as `chat` (or its RAG service, with `"mode": "rag"`). Earlier questions and answers in the call (the last 10) go to Claude with each new
question, so follow-ups like "and last month?" work. A new call starts a new conversation.
Callers can interrupt the assistant by speaking up, as on browser calls (`WEBRTC_BARGE_IN`).
For a video call the assistant answers audio only and tells the caller's UI its camera is
off. Hanging up on either side ends the session. If the signaling connection drops, every
call ends (as WebCall does for browsers) and the assistant signs in and reconnects with
backoff. If the same account signs in elsewhere (`session:replaced`), the assistant stops
and logs it, so two instances never fight over one account.

| Setting | Meaning |
|---|---|
| `WEBCALL_URL` | the WebCall server, e.g. `http://localhost:8080`; empty turns all agents' accounts off |
| `WEBCALL_GREETING` | spoken when a call to an agent without its own `greeting` connects (default `Hello! How can I help you?`; empty for none) |
| app `webcall.email`, `webcall.password` | the agent's account, usually `${IRRL_WEBCALL_EMAIL}` and `${IRRL_WEBCALL_PASSWORD}` from `.env`. It is registered as a company on first start if it does not exist (password 6–72 characters). If both are empty, that agent stays off WebCall |
| app `webcall.name` | the name callers see when the account is registered |
| app `webcall.mode` | `chat` (default): the app's assistant answers, with the call's history; `rag`: answers come straight from the app's RAG service, like `rtc/rag/offer` |

The ICE servers come from the WebCall server's `/api/config`, the same ones its browsers use.
Media still flows straight between the caller and ai-chatbot over UDP, so the deployment
notes above (ports, `WEBRTC_PUBLIC_IP`, TURN) apply.

## Booked calls

A user can ask for a call back from the right agent at a time they choose, like booking an
appointment. The **central agent** (the `central` app, "Front Desk" on WebCall) does the
booking: it has no subject of its own, only tools that book calls with the other agents.
At the booked time, that agent's WebCall account calls the user.

```
user ──calls "Front Desk" on WebCall──► central: "have the rental agent call me in a minute about my returns"
central ──schedule_call(agent=irrl, minutes_from_now=1, reason="your overdue returns")──► appointments table
                                     … 1 minute later …
scheduler ──► irrl's WebCall account ──call:invite──► user's WebCall rings: "Rental Assistant"
user accepts ──► "Hello Alice, this is Rental Assistant. You asked us to call you about your
                  overdue returns. How can I help?" ──► a normal call with the rental assistant
```

- **Who is called.** The person on the call with the central agent. WebCall tells the agent
  who is calling, and the tools book for that WebCall user only. So booking works on calls
  through WebCall, not through `chat` or browser rtc calls, which have no verified user.
- **Which agent.** Every app with a WebCall account can be booked (except the central agent
  itself). The central agent reads each app's `description` to pick the right one, or uses
  the one the user names.
- **When.** "In 5 minutes" or a clock time, in India time (IST), up to 90 days ahead.
- **The call.** The agent opens with the reason for the call, and its assistant knows the
  reason, so the user can carry on from there.
- **Retries.** If nobody answers, the user is offline or busy, the agent tries again after
  `SCHEDULE_RETRY_MINUTES`, up to `SCHEDULE_MAX_ATTEMPTS` attempts; then the appointment is
  `missed` or `failed`. A declined call is not retried.

The central agent's tools (`"source": "scheduler"` in `apps.json`):

| Tool | Does |
|---|---|
| `list_agents` | the agents that can call back, with their descriptions |
| `schedule_call` | books a call: `agent`, `minutes_from_now` or `time` (`YYYY-MM-DD HH:MM`, IST), `reason` |
| `list_scheduled_calls` | the caller's booked calls |
| `cancel_scheduled_call` | cancels one of the caller's calls that has not been made yet |

**The `appointments` table** (PostgreSQL, created at start-up from
`internal/schedule/schema.sql`):

| Column | Meaning |
|---|---|
| `id` | the appointment |
| `agent` | the app that calls, e.g. `irrl` |
| `user_id`, `user_name` | the WebCall user to call |
| `reason` | what the call is about, in English; the call opens with it |
| `scheduled_at` | when to call (moved forward on a retry) |
| `status` | `scheduled` → `calling` → `completed`; or `missed`, `declined`, `failed`, `cancelled` |
| `attempts`, `last_error` | tries so far, and why the last one did not get through (`offline`, `no-answer`, …) |
| `call_id` | the WebCall call of the latest attempt |
| `booked_by` | the agent that booked it (`central`) or `api` |
| `created_at`, `updated_at`, `answered_at`, `ended_at` | timestamps |

The scheduler checks for due appointments every 5 seconds. Run one ai-chatbot per database:
a WebCall account can be signed in only once anyway. On start-up, appointments left
`calling` by a crash are completed if the user had answered, and otherwise tried again.

**API**, for other systems and dashboards (only when `DATABASE_URL` is set):

```
POST   {prefix}/appointments       {"agent": "irrl", "user_id": 7, "user_name": "Alice",
                                    "minutes_from_now": 1, "reason": "your overdue returns"}
                                   (or "at": "2026-12-03T15:30:00+05:30")   → 201 the appointment
GET    {prefix}/appointments?user_id=7&status=scheduled,calling&limit=50 → {"appointments": [...]}
GET    {prefix}/appointments/{id}
DELETE {prefix}/appointments/{id}  cancels a scheduled call → 200, or 409 when it is no longer scheduled
```

| Setting | Meaning |
|---|---|
| `DATABASE_URL` | PostgreSQL for the appointments, e.g. `postgres://postgres@localhost:5432/aichatbot?sslmode=disable`; `psql -U postgres -d postgres -f db/setup.sql` creates that database and table. Empty turns booking off, and the `central` app is skipped |
| `SCHEDULE_MAX_ATTEMPTS` | tries per booked call before it counts as missed (default 3) |
| `SCHEDULE_RETRY_MINUTES` | wait between tries (default 2) |

## App config

`config/apps.json` holds one entry per app, with a `task` section, a `rag` section or both.
`task` is Claude's side: the system prompt and the tools, each calling the app's `backend`
(`"source": "backend"`, the default), its `rag` service (`"source": "rag"`) or the call
scheduler (`"source": "scheduler"`). `rag` is also what `transcriberag` queries directly. `base_url` and `api_key` can reference environment variables as `${NAME}` or
`${NAME:-default}`, so secrets stay in `.env`. The file is checked at start-up; a mistake
(unknown field, missing key, duplicate tool) stops the service with the app and field named.

```json
{
  "apps": {
    "irrl": {
      "task": {
        "system_prompt_file": "prompts/irrl_task.md",
        "backend": {
          "base_url": "${BACKEND_URL:-http://localhost:5080}",
          "path_prefix": "/irrl/chat-reports/",
          "auth_header": "X-Chatbot-Key",
          "api_key": "${BACKEND_API_KEY}",
          "data_field": "data",
          "health_endpoint": "order-status-summary"
        },
        "tools": [
          {
            "name": "fleet_status",
            "endpoint": "fleet-status",
            "description": "Current unit counts per product ...",
            "input_schema": {"type": "object", "properties": {}}
          }
        ]
      }
    },
    "bamboo": {
      "greeting": "Hi, this is BambooLoops. What would you like to know?",
      "task": {
        "system_prompt_file": "prompts/bamboo_task.md",
        "rag_first": true,
        "tools": [
          {"name": "search_knowledge", "source": "rag", "description": "Search the BambooLoops knowledge base ..."}
        ]
      },
      "rag": {"base_url": "${RAG_URL:-http://localhost:8000}", "query_path": "/api/v1/rag/query", "agent": "bamboo"}
    }
  }
}
```

| Field | Meaning |
|---|---|
| `task.system_prompt` / `system_prompt_file` | Claude's instructions, inline or in a file relative to `apps.json` |
| `backend.path_prefix` | put between `base_url` and each tool's `endpoint` |
| `backend.auth_header`, `api_key` | header sent with every request |
| `backend.data_field` | field of the JSON response passed to Claude; empty passes the whole body |
| `task.backend` | needed only when a tool has source `backend` |
| `tools[].source` | `backend` (default), `rag` or `scheduler`; a `rag` tool needs the app's `rag` section |
| `tools[].method`, `endpoint` | backend tools only. `GET` (default) or `DELETE` send the input as query parameters; `POST`, `PUT`, `PATCH` send it as a JSON body and count as actions |
| `tools[].input_schema` | JSON schema of the input Claude fills in. Inputs are checked against it (type, properties, required, `additionalProperties: false`, enum, items, minimum, maximum) before the tool runs; a bad input goes back to Claude as an error. Omit for no input on a backend tool, or `{"query": string}` on a rag tool |
| `rag.query_path` | defaults to `/api/v1/rag/query` |
| `rag.agent` | sent with every query as `"agent"`, so one RAG service can answer each agent from its own database: `POST /api/v1/rag/query {"question": "…", "agent": "bamboo"}`. Defaults to the app's name |
| `description` | what the agent handles; the central agent reads it to book calls with the right one |
| `webcall` | the agent's WebCall account: `email`, `password`, `name`, `mode` (see [Calls from WebCall](#calls-from-webcall)) |
| `tools[].source: "scheduler"` | a built-in booking tool (see [Booked calls](#booked-calls)); `description` and `input_schema` may be left out |
| `task.rag_first` | `true` sends every question to the app's RAG service **before** Claude. Claude gets the result with the question and answers from it, together with the earlier turns of the conversation. Claude keeps its tools, so it can search again with a standalone question for a follow-up the first search could not answer. The lookup shows in `tools_used` as `rag_first`. Needs the `rag` section; `bamboo` uses it |
| `greeting` | what the assistant says when a call to this app connects (WebRTC and WebCall), instead of `WEBRTC_GREETING` / `WEBCALL_GREETING` |

Restart the service after editing the file.

## Adding a question type

1. Add the endpoint to the app's backend. For the rental app: a read-only report in
   `pkg/irrl/chat_reports.go`, reusing its service logic, under `/irrl/chat-reports/<name>`.
2. Add a tool for it to the app's `tools` in `config/apps.json`, with a description that
   tells Claude when to use it.

To let an app's assistant search documents as well, give the app a `rag` section and a tool
with `"source": "rag"`. Claude can then combine live data and documents in one answer.

## Adding an app

Add an entry under `apps` in `config/apps.json`. Its name is the `{app}` URL segment
(lowercase letters, digits, `-`, `_`). No code change is needed.

## Layout

| Path | Purpose |
|---|---|
| `cmd/server` | entry point |
| `config/apps.json` | apps: tools, system prompts, backend and RAG URLs |
| `internal/api` | HTTP handlers (`handler.go`) and the language pipeline around the answer (`pipeline.go`) |
| `internal/appconfig` | loads and checks `config/apps.json` |
| `internal/sarvam` | speech-to-text and text-to-speech |
| `internal/rtc` | WebRTC sessions: signaling, PCMU audio, utterance detection, data channel |
| `internal/api/rtc.go` | the rtc routes and the responder that runs the pipeline for each turn and keeps the conversation |
| `internal/webcall` | the agents as WebCall users: sign-in, signaling, one rtc session per call, placing calls (`dial.go`) |
| `internal/schedule` | booked calls: the appointments table (`schema.sql`, `store.go`), booking (`service.go`), placing them when due (`scheduler.go`), the central agent's tools (`tools.go`) |
| `examples/webrtc-client.html` | browser test client for WebRTC |
| `internal/chat` | the orchestrator: Claude tool loop (`chat.go`), tools built from the app config (`tools.go`), tool input checks (`schema.go`) |
| `internal/backend` | client for an app's task backend |
| `internal/rag` | client for an app's RAG service |
| `internal/config` | settings from environment / `.env` |
