package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/pion/webrtc/v4"

	"aichatbot/internal/appconfig"
	"aichatbot/internal/chat"
	"aichatbot/internal/rtc"
	"aichatbot/internal/sarvam"
)

const (
	// maxOfferBytes caps the SDP offer body.
	maxOfferBytes = 64 << 10
	// maxHistory is how many earlier exchanges a conversation passes to Claude.
	maxHistory = 10
)

// rtcOfferRequest is the client's SDP offer, as RTCPeerConnection.localDescription gives
// it, and optionally who is calling.
type rtcOfferRequest struct {
	Type string `json:"type"`
	SDP  string `json:"sdp"`
	User struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"user"`
}

// maxUserLabel caps the caller label kept with a session.
const maxUserLabel = 80

// rtcOfferResponse is the server's SDP answer, ready for setRemoteDescription, and the
// session's id for DELETE.
type rtcOfferResponse struct {
	SessionID string `json:"session_id"`
	Type      string `json:"type"`
	SDP       string `json:"sdp"`
}

// rtcOffer opens a WebRTC call with the app's assistant (the chat pipeline: Claude and
// the app's tools). The client sends its offer with every ICE candidate in it (wait for
// gathering to finish) and gets back an answer that likewise needs no further signaling.
// Each call is a new, separate session.
func (h *Handler) rtcOffer(w http.ResponseWriter, r *http.Request) {
	if app := h.assistantApp(w, r); app != nil {
		greeting := app.greeting(h.rtcGreeting)
		h.openCall(w, r, h.rtcResponder(app, greeting), greeting)
	}
}

// rtcRAGOffer is rtcOffer for a call answered straight from the app's RAG service, as
// transcriberag answers: no Claude, so it needs no task section and only knows the
// app's documents.
func (h *Handler) rtcRAGOffer(w http.ResponseWriter, r *http.Request) {
	if app := h.ragApp(w, r); app != nil {
		greeting := app.greeting(h.rtcGreeting)
		h.openCall(w, r, h.ragResponder(app, greeting), greeting)
	}
}

// openCall reads the client's offer and opens a session answered by respond, which
// speaks greeting (if any) when the call connects.
func (h *Handler) openCall(w http.ResponseWriter, r *http.Request, respond rtc.Responder, greeting string) {
	var offer rtcOfferRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxOfferBytes)).Decode(&offer); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if offer.Type != "offer" || strings.TrimSpace(offer.SDP) == "" {
		writeError(w, http.StatusBadRequest, `type "offer" and sdp required`)
		return
	}

	name := r.PathValue("app")
	session, answer, err := h.rtc.Create(r.Context(),
		webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer.SDP},
		rtc.Options{
			App:     name,
			User:    userLabel(offer.User.ID, offer.User.Name),
			Respond: respond,
			Greet:   greeting != "",
		})
	switch {
	case errors.Is(err, rtc.ErrTooManySessions):
		writeError(w, http.StatusServiceUnavailable, "Too many open sessions, try again later")
		return
	case errors.Is(err, rtc.ErrBadOffer):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		log.Printf("rtc offer for app %q: %v", name, err)
		writeError(w, http.StatusInternalServerError, "Unable to open session")
		return
	}
	writeJSON(w, http.StatusOK, rtcOfferResponse{SessionID: session.ID, Type: "answer", SDP: answer.SDP})
}

// userLabel is "name (id)" for logs, trimmed and capped; the client chooses it, so it
// identifies nothing and only helps tell sessions apart.
func userLabel(id, name string) string {
	label := strings.TrimSpace(name)
	if id = strings.TrimSpace(id); id != "" {
		label = strings.TrimSpace(label + " (" + id + ")")
	}
	if r := []rune(label); len(r) > maxUserLabel {
		label = string(r[:maxUserLabel])
	}
	return strings.Map(func(r rune) rune {
		if r < ' ' { // no control characters in logs
			return -1
		}
		return r
	}, label)
}

// rtcClose ends a session. Closing the peer connection in the browser does the same.
func (h *Handler) rtcClose(w http.ResponseWriter, r *http.Request) {
	if !h.rtc.Close(r.PathValue("id")) {
		writeError(w, http.StatusNotFound, "unknown session")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// rtcTranscript tells the client what was heard (or typed) before the answer is ready.
type rtcTranscript struct {
	Type         string `json:"type"` // "transcript"
	Text         string `json:"text"`
	LanguageCode string `json:"language_code"`
}

// rtcAnswer carries chat's response fields; the audio goes on the audio track instead.
type rtcAnswer struct {
	Type string `json:"type"` // "answer"
	chatResponse
}

// NewResponder starts a conversation with appName's assistant, for a session opened
// elsewhere (e.g. a WebCall call). Each responder keeps its own history, so give every
// session a new one. The app's own greeting, else greeting, is spoken on the opening turn.
func (h *Handler) NewResponder(appName, greeting string) (rtc.Responder, error) {
	return h.NewCallResponder(appName, CallOptions{Mode: appconfig.ModeChat, Greeting: greeting, AppGreeting: true})
}

// NewRAGResponder is NewResponder for a call answered straight from appName's RAG
// service, as transcriberag answers.
func (h *Handler) NewRAGResponder(appName, greeting string) (rtc.Responder, error) {
	return h.NewCallResponder(appName, CallOptions{Mode: appconfig.ModeRAG, Greeting: greeting, AppGreeting: true})
}

// CallOptions shape one call's conversation.
type CallOptions struct {
	// Mode is appconfig.ModeChat (the app's assistant) or appconfig.ModeRAG.
	Mode string
	// Greeting is spoken when the call connects; empty for none. With AppGreeting the
	// app's own greeting, when it has one, is spoken instead.
	Greeting    string
	AppGreeting bool
	// Caller is who is on the call, for tools that act for them (booking a call).
	Caller *chat.Caller
	// History starts the conversation, e.g. with why the agent is calling.
	History []chat.Exchange
}

// NewCallResponder starts a conversation on a call to or from appName. Give every call a
// new one, so each keeps its own history.
func (h *Handler) NewCallResponder(appName string, opts CallOptions) (rtc.Responder, error) {
	app, ok := h.apps[appName]
	if !ok {
		return nil, fmt.Errorf("unknown app %q", appName)
	}
	greeting := opts.Greeting
	if opts.AppGreeting {
		greeting = app.greeting(greeting)
	}
	switch opts.Mode {
	case "", appconfig.ModeChat:
		if app.Assistant == nil {
			return nil, fmt.Errorf("app %q has no task section", appName)
		}
		return h.assistantResponder(app, greeting, opts.Caller, opts.History), nil
	case appconfig.ModeRAG:
		if app.RAG == nil {
			return nil, fmt.Errorf("app %q has no RAG service", appName)
		}
		return h.callResponder(ragAnswer(app), greeting, opts.History), nil
	}
	return nil, fmt.Errorf("unknown mode %q", opts.Mode)
}

// rtcGreeting is the event for the opening words of a call.
type rtcGreeting struct {
	Type string `json:"type"` // "greeting"
	Text string `json:"text"`
}

// conversationAnswer answers question in a call, given the call's earlier exchanges.
type conversationAnswer func(ctx context.Context, question string, history []chat.Exchange) (*chat.Result, error)

// rtcResponder answers one session's turns for app with the same pipeline as chat: speech
// to text, translation, Claude with the app's tools, translation back, text to speech.
//
// It is one conversation: every answered exchange (in English) is passed to Claude with
// the next question, so follow-ups like "and last month?" work.
func (h *Handler) rtcResponder(app *App, greeting string) rtc.Responder {
	return h.assistantResponder(app, greeting, nil, nil)
}

// assistantResponder is rtcResponder for a known caller, starting from history.
func (h *Handler) assistantResponder(app *App, greeting string, caller *chat.Caller, history []chat.Exchange) rtc.Responder {
	return h.callResponder(func(ctx context.Context, question string, history []chat.Exchange) (*chat.Result, error) {
		return app.Assistant.Run(ctx, chat.Request{
			Question:      question,
			ReplyLanguage: sarvam.SpeechLanguages[english],
			History:       history,
			Caller:        caller,
		})
	}, greeting, history)
}

// ragResponder answers one session's turns straight from app's RAG service, like
// transcriberag: the same speech and translation steps, without Claude. The RAG service
// takes one question at a time, so each question has to stand on its own: a follow-up
// like "and the fee?" is sent as it is.
func (h *Handler) ragResponder(app *App, greeting string) rtc.Responder {
	return h.callResponder(ragAnswer(app), greeting, nil)
}

// ragAnswer answers from app's RAG service, ignoring the conversation.
func ragAnswer(app *App) conversationAnswer {
	ask := askRAG(app)
	return func(ctx context.Context, question string, _ []chat.Exchange) (*chat.Result, error) {
		return ask(ctx, question)
	}
}

// callResponder answers one session's turns with answer, which gets the question in
// English and the call's earlier exchanges (the last maxHistory), starting with start.
// The opening turn speaks greeting. A spoken question gets a spoken reply unless the turn
// says otherwise, as on chat. The session calls it one turn at a time, so the history
// needs no lock.
func (h *Handler) callResponder(answer conversationAnswer, greeting string, start []chat.Exchange) rtc.Responder {
	history := append([]chat.Exchange(nil), start...)
	ask := func(ctx context.Context, question string) (*chat.Result, error) {
		return answer(ctx, question, history)
	}
	asked := 0 // questions so far, to vary the fillers

	return func(ctx context.Context, turn rtc.Turn, emit func(any)) []byte {
		if turn.Opening {
			return h.greet(greeting, emit)
		}
		var q *question
		if turn.Audio != nil {
			transcript, err := h.speech.Transcribe(turn.Audio, "utterance.wav")
			if err != nil {
				log.Printf("rtc speech-to-text failed: %v", err)
				emit(rtc.NewErrorEvent(errors.New("could not understand the audio")))
				return nil
			}
			if strings.TrimSpace(transcript.Transcript) == "" {
				return nil // noise, not speech
			}
			q = &question{text: transcript.Transcript, languageCode: transcript.LanguageCode, spoken: true, speak: turn.Speak}
		} else {
			var err error
			if q, _, err = h.typedQuestion(turn.Text, turn.Speak); err != nil {
				emit(rtc.NewErrorEvent(err))
				return nil
			}
		}
		emit(rtcTranscript{Type: "transcript", Text: q.text, LanguageCode: q.languageCode})

		speak := q.spoken
		if q.speak != nil {
			speak = *q.speak
		}
		say := turn.Say
		if !speak {
			say = nil // a written reply: nothing to fill with speech
		}
		stopFillers := h.startFillers(ctx, asked, replyLanguage(q.languageCode), say, emit)
		asked++
		ex := h.process(ctx, q, ask, speak)
		stopFillers()
		if ctx.Err() != nil {
			return nil // interrupted, or the client left
		}
		if ex.questionEnglish != "" && ex.answerEnglish() != "" {
			history = append(history, chat.Exchange{Question: ex.questionEnglish, Answer: ex.answerEnglish()})
			if len(history) > maxHistory {
				history = history[len(history)-maxHistory:]
			}
		}
		response := newChatResponse(q, ex)
		response.AudioBase64, response.AudioMime = "", ""
		emit(rtcAnswer{Type: "answer", chatResponse: response})

		if ex.audioBase64 == "" {
			return nil
		}
		return decodeSpeech(ex.audioBase64, emit)
	}
}

// greet voices the greeting in its own language (detected by Sarvam; English when it
// can't be voiced).
func (h *Handler) greet(greeting string, emit func(any)) []byte {
	if strings.TrimSpace(greeting) == "" {
		return nil
	}
	emit(rtcGreeting{Type: "greeting", Text: greeting})
	code, err := h.speech.DetectLanguage(greeting)
	if _, ok := sarvam.SpeechLanguages[code]; err != nil || !ok {
		code = english
	}
	audio, err := h.speech.TextToSpeech(greeting, code)
	if err != nil {
		log.Printf("greeting text-to-speech failed: %v", err)
		return nil
	}
	return decodeSpeech(audio, emit)
}

func decodeSpeech(audioBase64 string, emit func(any)) []byte {
	wav, err := base64.StdEncoding.DecodeString(audioBase64)
	if err != nil {
		emit(rtc.NewErrorEvent(fmt.Errorf("text-to-speech returned bad audio: %w", err)))
		return nil
	}
	return wav
}
