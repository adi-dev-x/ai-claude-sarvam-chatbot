package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"aichatbot/internal/chat"
	"aichatbot/internal/sarvam"
)

// english is the language every question is answered in before translating back.
const english = "en-IN"

// question is the user's question as read from the request.
type question struct {
	text         string
	languageCode string // as detected; may be empty or one Sarvam cannot translate
	spoken       bool   // the question came as audio
	speak        *bool  // the client's choice of a spoken reply; nil when it did not say
}

// answerFunc answers an English question in English. The Result may be non-nil with an
// error, listing the tool calls made before the failure.
type answerFunc func(ctx context.Context, question string) (*chat.Result, error)

// exchange is what the pipeline produced for one question. After a failed step the later
// fields stay empty and err is set.
type exchange struct {
	replyCode       string
	questionEnglish string
	result          *chat.Result
	answer          string
	audioBase64     string
	err             error
}

func (ex exchange) answerEnglish() string {
	if ex.result == nil {
		return ""
	}
	return ex.result.Answer
}

func (ex exchange) errorText() string {
	if ex.err == nil {
		return ""
	}
	return ex.err.Error()
}

func (ex exchange) failed(step string, err error) exchange {
	log.Printf("%s failed: %v", step, err)
	ex.err = err
	return ex
}

// process runs the language pipeline around answer:
//  1. translate the question to English
//  2. answer it in English
//  3. translate the answer back to the user's language
//  4. when speak is set, voice it
func (h *Handler) process(ctx context.Context, q *question, answer answerFunc, speak bool) exchange {
	// The question is translated from its own language; the reply goes back in that
	// language when Sarvam can voice it, otherwise in English.
	questionCode := q.languageCode
	if !sarvam.TranslateLanguages[questionCode] {
		questionCode = english
	}
	ex := exchange{replyCode: replyLanguage(q.languageCode)}
	log.Printf("question language %q, reply language %s", q.languageCode, ex.replyCode)

	var err error
	if ex.questionEnglish, err = h.speech.Translate(q.text, questionCode, english); err != nil {
		return ex.failed("question translation", err)
	}
	ex.result, err = answer(ctx, ex.questionEnglish)
	if err != nil {
		return ex.failed("answer", err)
	}
	if ex.answer, err = h.speech.Translate(ex.result.Answer, english, ex.replyCode); err != nil {
		return ex.failed("answer translation", err)
	}
	if speak {
		if ex.audioBase64, err = h.speech.TextToSpeech(ex.answer, ex.replyCode); err != nil {
			return ex.failed("text-to-speech", err)
		}
	}
	return ex
}

// replyLanguage is the language to answer a question in code: its own when Sarvam can
// voice it, otherwise English.
func replyLanguage(code string) string {
	if _, ok := sarvam.SpeechLanguages[code]; !ok {
		return english
	}
	return code
}

// question reads the question from the request, or writes the error and returns nil.
func (h *Handler) question(w http.ResponseWriter, r *http.Request) *question {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	q, status, err := h.readQuestion(r)
	if err != nil {
		writeError(w, status, err.Error())
		return nil
	}
	return q
}

// readQuestion takes the user's question from the request in one of these forms:
//   - JSON body {"text": "...", "speak": true}
//   - form fields "text" and "speak" (multipart or URL-encoded)
//   - multipart file "audio" (with an optional "speak" field), transcribed by Sarvam
//
// Typed text can be in any language; Sarvam detects it so the reply can match.
// On failure it returns the HTTP status to reply with.
func (h *Handler) readQuestion(r *http.Request) (*question, int, error) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var body struct {
			Text  string `json:"text"`
			Speak *bool  `json:"speak"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, http.StatusBadRequest, errors.New("Invalid JSON body")
		}
		return h.typedQuestion(body.Text, body.Speak)
	}

	if err := r.ParseMultipartForm(maxUploadBytes); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return nil, http.StatusBadRequest, errors.New("Unable to read request")
	}
	var speak *bool
	if value := r.FormValue("speak"); value != "" {
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			return nil, http.StatusBadRequest, errors.New("speak must be true or false")
		}
		speak = &parsed
	}
	if text := r.FormValue("text"); strings.TrimSpace(text) != "" {
		return h.typedQuestion(text, speak)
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

	result, err := h.speech.Transcribe(audio, header.Filename)
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	return &question{text: result.Transcript, languageCode: result.LanguageCode, spoken: true, speak: speak}, 0, nil
}

// typedQuestion wraps typed text as a question, with its language detected by Sarvam.
// If detection fails the question is still answered, with the reply falling back to English.
func (h *Handler) typedQuestion(text string, speak *bool) (*question, int, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, http.StatusBadRequest, errors.New("Text required")
	}
	code, err := h.speech.DetectLanguage(text)
	if err != nil {
		log.Printf("language detection failed: %v", err)
	}
	return &question{text: text, languageCode: code, speak: speak}, 0, nil
}
