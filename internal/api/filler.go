package api

import (
	"context"
	"encoding/base64"
	"log"
	"sync"
	"time"
)

// Fillers: on a call, the caller hears something while the answer is prepared ("One
// moment, let me check that.") instead of silence. Each is said only if the answer is not
// ready by then, in the caller's language, and the answer plays right after.

var (
	// fillerAgain is how long after one filler the next is said, while the answer is
	// still not ready.
	fillerAgain = 6 * time.Second

	// fillersFirst are said first, one per question in turn, so the caller doesn't hear
	// the same words every time.
	fillersFirst = []string{
		"One moment, let me check that.",
		"Let me look into that for you.",
		"Just a second, I'm checking.",
	}
	// fillersWaiting are said when the answer takes longer still, at most once each.
	fillersWaiting = []string{
		"Thanks for waiting, I'm still working on it.",
		"Almost there, just a moment more.",
	}
)

// rtcFiller tells the client what is said while it waits.
type rtcFiller struct {
	Type string `json:"type"` // "filler"
	Text string `json:"text"`
}

// fillerSpeech is a filler in one language, ready to play.
type fillerSpeech struct {
	text string // in the language
	wav  []byte
}

// EnableFillers makes calls say a filler when an answer isn't ready after the given
// time; 0 turns them off.
func (h *Handler) EnableFillers(after time.Duration) {
	h.fillerAfter = after
}

// startFillers says fillers to the caller (through say) while the answer to the n-th
// question of the call is prepared, in the reply language code. Call the returned stop as
// soon as the answer is ready: nothing is said after it returns.
func (h *Handler) startFillers(ctx context.Context, n int, code string, say func([]byte), emit func(any)) (stop func()) {
	if h.fillerAfter <= 0 || say == nil {
		return func() {}
	}
	phrases := append([]string{fillersFirst[n%len(fillersFirst)]}, fillersWaiting...)

	var mu sync.Mutex
	stopped := false
	done := make(chan struct{})
	go func() {
		next := time.Now().Add(h.fillerAfter)
		for _, phrase := range phrases {
			// Get it ready (a cache hit after the first time) while waiting.
			speech := h.filler(phrase, code)
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-time.After(time.Until(next)):
			}
			next = time.Now().Add(fillerAgain)
			if speech == nil {
				continue
			}
			mu.Lock()
			if !stopped {
				emit(rtcFiller{Type: "filler", Text: speech.text})
				say(speech.wav)
			}
			mu.Unlock()
		}
	}()
	return func() {
		mu.Lock()
		defer mu.Unlock()
		if !stopped {
			stopped = true
			close(done)
		}
	}
}

// filler is phrase (English) translated to code and voiced, or nil if that failed. Each
// is made once and kept.
func (h *Handler) filler(phrase, code string) *fillerSpeech {
	key := code + "\x00" + phrase
	if cached, ok := h.fillers.Load(key); ok {
		return cached.(*fillerSpeech)
	}
	text := phrase
	if code != english {
		translated, err := h.speech.Translate(phrase, english, code)
		if err != nil {
			log.Printf("filler translation to %s failed: %v", code, err)
			return nil
		}
		text = translated
	}
	audio, err := h.speech.TextToSpeech(text, code)
	if err != nil {
		log.Printf("filler text-to-speech in %s failed: %v", code, err)
		return nil
	}
	wav, err := base64.StdEncoding.DecodeString(audio)
	if err != nil {
		log.Printf("filler text-to-speech in %s returned bad audio: %v", code, err)
		return nil
	}
	speech := &fillerSpeech{text: text, wav: wav}
	h.fillers.Store(key, speech)
	return speech
}
