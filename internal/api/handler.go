// Package api exposes the voice chatbot over HTTP.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"aichatbot/internal/agentrunner"
	"aichatbot/internal/backend"
	"aichatbot/internal/rag"
	"aichatbot/internal/sarvam"
)

const maxUploadBytes = 10 << 20

type Handler struct {
	sarvam  *sarvam.Client
	bot     agentrunner.AgentRunner
	reports *backend.Client
	rag     *rag.Client
}

func NewHandler(sarvamClient *sarvam.Client, bot agentrunner.AgentRunner, reports *backend.Client, ragClient *rag.Client) *Handler {
	return &Handler{sarvam: sarvamClient, bot: bot, reports: reports, rag: ragClient}
}

// Routes registers the endpoints, wrapped in CORS for allowedOrigin.
func (h *Handler) Routes(allowedOrigin string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /irrl/ai/irrl/transcribe", h.transcribe)
	mux.HandleFunc("POST /irrl/ai/bamboo/transcribe", h.bambootranscribe)
	mux.HandleFunc("GET /irrl/ai/health", h.health)
	return withCORS(mux, allowedOrigin)
}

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

// transcribe answers a question about the rental app's reports (see serve for the input forms).
func (h *Handler) transcribe(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, func(ctx context.Context, question string) (string, error) {
		return h.bot.Answer(ctx, question, sarvam.SpeechLanguages[english])
	})
}

// bambootranscribe answers a BambooLoops question from the RAG service (see serve for the input forms).
func (h *Handler) bambootranscribe(w http.ResponseWriter, r *http.Request) {
	h.serve(w, r, func(ctx context.Context, question string) (string, error) {
		result, err := h.rag.Query(ctx, question)
		if err != nil {
			return "", err
		}
		return stripCitations(result.Answer), nil
	})
}

// english is the language every question is answered in before translating back.
const english = "en-IN"

// answerFunc answers an English question in English.
type answerFunc func(ctx context.Context, question string) (string, error)

// serve runs the shared pipeline:
//  1. read the question, spoken or typed, and its language
//  2. translate it to English
//  3. answer it in English
//  4. translate the answer back to the user's language and speak it
func (h *Handler) serve(w http.ResponseWriter, r *http.Request, answer answerFunc) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)

	question, status, err := h.readQuestion(r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}

	// The question is translated from its own language; the reply goes back in that
	// language when Sarvam can voice it, otherwise in English.
	questionCode := question.LanguageCode
	if !isKnownLanguage(questionCode) {
		questionCode = english
	}
	replyCode := question.LanguageCode
	if _, ok := sarvam.SpeechLanguages[replyCode]; !ok {
		replyCode = english
	}
	log.Printf("question language %q, reply language %s", question.LanguageCode, replyCode)

	response := transcribeResponse{
		Transcript:        question.Transcript,
		LanguageCode:      question.LanguageCode,
		ReplyLanguageCode: replyCode,
		AudioMime:         "audio/wav",
	}
	fail := func(step string, err error) {
		log.Printf("%s failed: %v", step, err)
		response.Error = err.Error()
		writeJSON(w, http.StatusOK, response)
	}

	questionEnglish, err := h.sarvam.Translate(question.Transcript, questionCode, english)
	if err != nil {
		fail("question translation", err)
		return
	}
	response.QuestionEnglish = questionEnglish

	answerEnglish, err := answer(r.Context(), questionEnglish)
	if err != nil {
		fail("answer", err)
		return
	}
	response.AnswerEnglish = answerEnglish

	text, err := h.sarvam.Translate(answerEnglish, english, replyCode)
	if err != nil {
		fail("answer translation", err)
		return
	}
	response.Answer = text

	audioBase64, err := h.sarvam.TextToSpeech(text, replyCode)
	if err != nil {
		fail("text-to-speech", err)
		return
	}
	response.AudioBase64 = audioBase64
	writeJSON(w, http.StatusOK, response)
}

// isKnownLanguage reports whether code is a language Sarvam can translate from.
func isKnownLanguage(code string) bool {
	return sarvam.TranslateLanguages[code]
}

// readQuestion takes the user's question from the request in one of these forms:
//   - JSON body {"text": "..."}
//   - form field "text" (multipart or URL-encoded)
//   - multipart file "audio", transcribed by Sarvam
//
// Typed text can be in any language; Sarvam detects it so the reply can match.
// On failure it returns the HTTP status to reply with.
func (h *Handler) readQuestion(r *http.Request) (*sarvam.Transcript, int, error) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, http.StatusBadRequest, errors.New("Invalid JSON body")
		}
		return h.typedQuestion(body.Text)
	}

	if err := r.ParseMultipartForm(maxUploadBytes); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return nil, http.StatusBadRequest, errors.New("Unable to read request")
	}
	if text := r.FormValue("text"); strings.TrimSpace(text) != "" {
		return h.typedQuestion(text)
	}

	file, header, err := r.FormFile("audio")
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("Audio file or text required")
	}
	defer file.Close()

	audio, err := io.ReadAll(file)
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("Unable to read audio")
	}

	result, err := h.sarvam.Transcribe(audio, header.Filename)
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	return result, 0, nil
}

// typedQuestion wraps typed text as a transcript, with its language detected by Sarvam.
// If detection fails the question is still answered, with the reply falling back to English.
func (h *Handler) typedQuestion(text string) (*sarvam.Transcript, int, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, http.StatusBadRequest, errors.New("Text required")
	}
	code, err := h.sarvam.DetectLanguage(text)
	if err != nil {
		log.Printf("language detection failed: %v", err)
	}
	return &sarvam.Transcript{Transcript: text, LanguageCode: code}, 0, nil
}

// citationPattern matches source references such as [Doc.pdf, pp. 10-16] in RAG answers.
var citationPattern = regexp.MustCompile(`\s*\[[^\]]*\.(?:pdf|docx?|txt|md)[^\]]*\]`)

// stripCitations removes source references and markdown emphasis so the answer reads
// naturally when translated and spoken.
func stripCitations(s string) string {
	s = citationPattern.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "**", "")
	return strings.TrimSpace(s)
}

func (h *Handler) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := h.reports.Ping(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func withCORS(next http.Handler, allowedOrigin string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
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
