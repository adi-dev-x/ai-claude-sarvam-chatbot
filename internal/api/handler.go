// Package api exposes the assistant over HTTP. Handlers only read requests and write
// responses: answering is the orchestrator's job (package chat), and the language steps
// around it are in pipeline.go.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"aichatbot/internal/backend"
	"aichatbot/internal/chat"
	"aichatbot/internal/rag"
	"aichatbot/internal/rtc"
	"aichatbot/internal/sarvam"
	"aichatbot/internal/schedule"
)

const maxUploadBytes = 10 << 20

// Speech is the speech and language service; *sarvam.Client implements it.
type Speech interface {
	Transcribe(audio []byte, filename string) (*sarvam.Transcript, error)
	DetectLanguage(text string) (string, error)
	Translate(text, sourceCode, targetCode string) (string, error)
	TextToSpeech(text, languageCode string) (string, error)
}

// Assistant answers a question with Claude and the app's tools; *chat.Bot implements it.
type Assistant interface {
	Run(ctx context.Context, req chat.Request) (*chat.Result, error)
}

// App is one application the assistant answers for, chosen by the {app} path segment.
type App struct {
	// Assistant answers chat and transcribetask; nil when the app has no task section.
	Assistant Assistant
	// Backend is the app's task backend, checked by health; nil when it has none.
	Backend *backend.Client
	// RAG answers transcriberag and RAG calls; nil when the app has no RAG service.
	RAG chat.KnowledgeSearcher
	// Greeting, when set, opens calls to this app instead of the global greeting.
	Greeting string
}

// greeting is what a call to app opens with: its own greeting, else fallback.
func (app *App) greeting(fallback string) string {
	if app.Greeting != "" {
		return app.Greeting
	}
	return fallback
}

type Handler struct {
	speech Speech
	apps   map[string]*App
	// rtc serves WebRTC sessions; nil leaves the rtc routes out.
	rtc *rtc.Manager
	// rtcGreeting is spoken when an rtc session connects; empty for none.
	rtcGreeting string
	// fillerAfter is how long a caller waits for an answer before hearing a filler
	// ("one moment"); 0 for none. fillers keeps them, voiced, by language.
	fillerAfter time.Duration
	fillers     sync.Map
	// appointments books calls; nil leaves the appointment routes out.
	appointments *schedule.Service
}

func NewHandler(speech Speech, apps map[string]*App) *Handler {
	return &Handler{speech: speech, apps: apps}
}

// EnableRTC adds the WebRTC routes, served by sessions. greeting, when not empty, is
// spoken to each caller when the call connects.
func (h *Handler) EnableRTC(sessions *rtc.Manager, greeting string) {
	h.rtc, h.rtcGreeting = sessions, greeting
}

// Routes registers the endpoints under prefix (e.g. "/irrl/ai"), wrapped in CORS for allowedOrigin.
func (h *Handler) Routes(prefix, allowedOrigin string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+prefix+"/{app}/chat", h.chat)
	mux.HandleFunc("POST "+prefix+"/{app}/transcribetask", h.transcribeTask)
	mux.HandleFunc("POST "+prefix+"/{app}/transcriberag", h.transcribeRAG)
	mux.HandleFunc("GET "+prefix+"/health", h.health)
	if h.rtc != nil {
		mux.HandleFunc("POST "+prefix+"/{app}/rtc/offer", h.rtcOffer)
		mux.HandleFunc("POST "+prefix+"/{app}/rtc/rag/offer", h.rtcRAGOffer)
		mux.HandleFunc("DELETE "+prefix+"/rtc/sessions/{id}", h.rtcClose)
	}
	if h.appointments != nil {
		mux.HandleFunc("POST "+prefix+"/appointments", h.bookAppointment)
		mux.HandleFunc("GET "+prefix+"/appointments", h.listAppointments)
		mux.HandleFunc("GET "+prefix+"/appointments/{id}", h.getAppointment)
		mux.HandleFunc("DELETE "+prefix+"/appointments/{id}", h.cancelAppointment)
	}
	return withCORS(mux, allowedOrigin)
}

// transcribeResponse is the reply of transcribetask and transcriberag; existing clients
// depend on its shape.
type transcribeResponse struct {
	Transcript        string `json:"transcript"`
	LanguageCode      string `json:"language_code"`
	ReplyLanguageCode string `json:"reply_language_code"`
	// QuestionEnglish and AnswerEnglish are what the answering step saw and produced.
	QuestionEnglish string `json:"question_english,omitempty"`
	AnswerEnglish   string `json:"answer_english,omitempty"`
	Answer          string `json:"answer"`
	AudioBase64     string `json:"audio_base64"`
	AudioMime       string `json:"audio_mime"`
	Error           string `json:"error,omitempty"`
}

// chatResponse is the reply of chat: transcribeResponse's fields, with the audio only when
// spoken, plus how the question was answered.
type chatResponse struct {
	Transcript        string `json:"transcript"`
	LanguageCode      string `json:"language_code"`
	ReplyLanguageCode string `json:"reply_language_code"`
	QuestionEnglish   string `json:"question_english,omitempty"`
	AnswerEnglish     string `json:"answer_english,omitempty"`
	Answer            string `json:"answer"`
	// Intent is knowledge, live_data, combined, action or none (see package chat).
	Intent    string          `json:"intent,omitempty"`
	ToolsUsed []chat.ToolCall `json:"tools_used"`
	// AudioBase64 is set when the reply was spoken: by default when the question was
	// audio, or as the request's "speak" says.
	AudioBase64 string `json:"audio_base64,omitempty"`
	AudioMime   string `json:"audio_mime,omitempty"`
	Error       string `json:"error,omitempty"`
}

// chat answers a question with Claude, which picks the app's tools (backend endpoints, RAG
// lookups or several of them). See readQuestion for the input forms.
func (h *Handler) chat(w http.ResponseWriter, r *http.Request) {
	app := h.assistantApp(w, r)
	if app == nil {
		return
	}
	q := h.question(w, r)
	if q == nil {
		return
	}
	speak := q.spoken
	if q.speak != nil {
		speak = *q.speak
	}

	ex := h.process(r.Context(), q, askAssistant(app), speak)
	writeJSON(w, http.StatusOK, newChatResponse(q, ex))
}

// newChatResponse builds chat's reply from the question and what the pipeline produced.
func newChatResponse(q *question, ex exchange) chatResponse {
	response := chatResponse{
		Transcript:        q.text,
		LanguageCode:      q.languageCode,
		ReplyLanguageCode: ex.replyCode,
		QuestionEnglish:   ex.questionEnglish,
		AnswerEnglish:     ex.answerEnglish(),
		Answer:            ex.answer,
		ToolsUsed:         []chat.ToolCall{},
		AudioBase64:       ex.audioBase64,
		Error:             ex.errorText(),
	}
	if ex.result != nil {
		response.Intent = ex.result.Intent
		if ex.result.ToolCalls != nil {
			response.ToolsUsed = ex.result.ToolCalls
		}
	}
	if ex.audioBase64 != "" {
		response.AudioMime = "audio/wav"
	}
	return response
}

// transcribeTask answers a question with Claude and the app's tools, always spoken.
// Kept for existing clients; chat is the same with a choice of spoken reply.
func (h *Handler) transcribeTask(w http.ResponseWriter, r *http.Request) {
	if app := h.assistantApp(w, r); app != nil {
		h.transcribe(w, r, askAssistant(app))
	}
}

// transcribeRAG answers a question straight from the app's RAG service, which only reads
// its documents. Always spoken.
func (h *Handler) transcribeRAG(w http.ResponseWriter, r *http.Request) {
	fmt.Println("reached----")
	if app := h.ragApp(w, r); app != nil {
		h.transcribe(w, r, askRAG(app))
	}
}

// transcribe runs the pipeline with a spoken reply and writes transcribeResponse.
func (h *Handler) transcribe(w http.ResponseWriter, r *http.Request, answer answerFunc) {
	q := h.question(w, r)
	if q == nil {
		return
	}
	ex := h.process(r.Context(), q, answer, true)
	writeJSON(w, http.StatusOK, transcribeResponse{
		Transcript:        q.text,
		LanguageCode:      q.languageCode,
		ReplyLanguageCode: ex.replyCode,
		QuestionEnglish:   ex.questionEnglish,
		AnswerEnglish:     ex.answerEnglish(),
		Answer:            ex.answer,
		AudioBase64:       ex.audioBase64,
		AudioMime:         "audio/wav",
		Error:             ex.errorText(),
	})
}

// askAssistant answers with the app's assistant, in English.
func askAssistant(app *App) answerFunc {
	return func(ctx context.Context, question string) (*chat.Result, error) {
		return app.Assistant.Run(ctx, chat.Request{Question: question, ReplyLanguage: sarvam.SpeechLanguages[english]})
	}
}

// askRAG answers straight from the app's RAG service, in English, without Claude.
func askRAG(app *App) answerFunc {
	return func(ctx context.Context, question string) (*chat.Result, error) {
		result, err := app.RAG.Query(ctx, question)
		if err != nil {
			return nil, err
		}
		return &chat.Result{Answer: rag.CleanAnswer(result.Answer), Intent: chat.IntentKnowledge}, nil
	}
}

// app returns the app named by the {app} path segment, or writes a 404 and returns nil.
func (h *Handler) app(w http.ResponseWriter, r *http.Request) (string, *App) {
	name := r.PathValue("app")
	app, ok := h.apps[name]
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("unknown app %q", name))
		return name, nil
	}
	return name, app
}

// assistantApp is app for routes that need the assistant: it also writes a 404 when the
// app has no task section.
func (h *Handler) assistantApp(w http.ResponseWriter, r *http.Request) *App {
	name, app := h.app(w, r)
	if app == nil {
		return nil
	}
	if app.Assistant == nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("app %q has no task section", name))
		return nil
	}
	return app
}

// ragApp is app for routes that answer from the RAG service: it also writes a 404 when
// the app has none.
func (h *Handler) ragApp(w http.ResponseWriter, r *http.Request) *App {
	name, app := h.app(w, r)
	if app == nil {
		return nil
	}
	if app.RAG == nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("app %q has no RAG service", name))
		return nil
	}
	return app
}

// health checks each app's task backend and reports "ok", "not checked" (no health
// endpoint configured) or the error per app. Any error makes it a 503.
func (h *Handler) health(w http.ResponseWriter, r *http.Request) {
	names := make([]string, 0, len(h.apps))
	for name, app := range h.apps {
		if app.Backend != nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	status, apps := "ok", make(map[string]string, len(names))
	for _, name := range names {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		err := h.apps[name].Backend.Ping(ctx)
		cancel()
		switch {
		case err == nil:
			apps[name] = "ok"
		case errors.Is(err, backend.ErrNoHealthCheck):
			apps[name] = "not checked"
		default:
			apps[name] = err.Error()
			status = "unavailable"
		}
	}

	code := http.StatusOK
	if status != "ok" {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{"status": status, "apps": apps})
}

func withCORS(next http.Handler, allowedOrigin string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Access-Control-Max-Age", "86400")
		if allowedOrigin != "*" {
			w.Header().Add("Vary", "Origin")
		}

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
