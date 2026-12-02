# ai-chatbot

Multilingual voice assistant for several apps. The user speaks or types a question in
Malayalam, Hindi, English or another Indian language, and gets the answer back as text and as
speech in the same language.

Each app is defined in `config/apps.json` and is picked by the `{app}` segment of the URL:

- `transcribetask`: Claude answers using the app's backend endpoints as tools. For live data
  and for starting workflows or tasks. (`irrl`: the rental app's reports.)
- `transcriberag`: the app's RAG service answers from its documents. Read-only.
  (`bamboo`: BambooLoops knowledge.)

```
audio ─► Sarvam speech-to-text (detects language) ─┐
text  ─► Sarvam language detection ────────────────┤
                                                   ▼
         Sarvam translate: question → English
      ─► answer in English (Claude + the app's backend tools, or the app's RAG service)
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
| `POST {prefix}/{app}/transcribetask` | Claude + the app's `task` tools, e.g. `/irrl/ai/irrl/transcribetask` |
| `POST {prefix}/{app}/transcriberag` | the app's `rag` service, e.g. `/irrl/ai/bamboo/transcriberag` |
| `GET {prefix}/health` | checks each app's task backend |

An unknown app, or an app without the `task` or `rag` section the route needs, gets a 404.

Both POST routes accept the question in any of these forms (max 10 MB):

- multipart form with the recording in field `audio`
- multipart or URL-encoded form with typed text in field `text`
- JSON body `{"text": "..."}`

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

`GET {prefix}/health` calls each task backend's `health_endpoint` and returns
`{"status": "ok", "apps": {"irrl": "ok"}}`, or a 503 with `"status": "unavailable"` and the
error per app. Apps without a `health_endpoint` show `"not checked"`.

## App config

`config/apps.json` holds one entry per app, with a `task` section, a `rag` section or both.
`base_url` and `api_key` can reference environment variables as `${NAME}` or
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
      "rag": {"base_url": "${RAG_URL:-http://localhost:8000}", "query_path": "/api/v1/rag/query"}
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
| `tools[].method` | `GET` (default) or `DELETE` send the input as query parameters; `POST`, `PUT`, `PATCH` as a JSON body |
| `tools[].input_schema` | JSON schema of the input Claude fills in; omit for no input |
| `rag.query_path` | defaults to `/api/v1/rag/query` |

Restart the service after editing the file.

## Adding a question type

1. Add the endpoint to the app's backend. For the rental app: a read-only report in
   `pkg/irrl/chat_reports.go`, reusing its service logic, under `/irrl/chat-reports/<name>`.
2. Add a tool for it to the app's `tools` in `config/apps.json`, with a description that
   tells Claude when to use it.

## Adding an app

Add an entry under `apps` in `config/apps.json`. Its name is the `{app}` URL segment
(lowercase letters, digits, `-`, `_`). No code change is needed.

## Layout

| Path | Purpose |
|---|---|
| `cmd/server` | entry point |
| `config/apps.json` | apps: tools, system prompts, backend and RAG URLs |
| `internal/api` | HTTP handler |
| `internal/appconfig` | loads and checks `config/apps.json` |
| `internal/sarvam` | speech-to-text and text-to-speech |
| `internal/chat` | Claude tool loop, with tools built from the app config |
| `internal/backend` | client for an app's task backend |
| `internal/rag` | client for an app's RAG service |
| `internal/config` | settings from environment / `.env` |
