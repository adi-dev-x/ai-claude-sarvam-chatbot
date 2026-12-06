package api

import (
	"context"
	"encoding/base64"
	"strings"
	"sync"
	"testing"
	"time"

	"aichatbot/internal/chat"
	"aichatbot/internal/rtc"
)

// voicedSpeech is fakeSpeech whose text-to-speech returns the text as "audio" (valid
// base64), counting each call.
type voicedSpeech struct {
	fakeSpeech
	voiced map[string]int
}

func (v *voicedSpeech) TextToSpeech(text, language string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.voiced == nil {
		v.voiced = map[string]int{}
	}
	v.voiced[text]++
	return base64.StdEncoding.EncodeToString([]byte("voice:" + text)), nil
}

func (v *voicedSpeech) count(text string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.voiced[text]
}

// gatedAssistant answers once released, like a slow RAG or Claude call.
type gatedAssistant struct{ release chan struct{} }

func (g *gatedAssistant) Run(ctx context.Context, req chat.Request) (*chat.Result, error) {
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return liveDataResult(), nil
}

// events collects emitted events and said audio, from any goroutine.
type events struct {
	mu   sync.Mutex
	all  []any
	said []string
}

func (e *events) emit(ev any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.all = append(e.all, ev)
}

func (e *events) say(wav []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.said = append(e.said, string(wav))
}

func (e *events) snapshot() ([]any, []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]any(nil), e.all...), append([]string(nil), e.said...)
}

func (e *events) waitSaid(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, said := e.snapshot(); len(said) >= n {
			return
		}
		if time.Now().After(deadline) {
			_, said := e.snapshot()
			t.Fatalf("said %d fillers, want %d: %q", len(said), n, said)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func shortFillers(t *testing.T) {
	old := fillerAgain
	fillerAgain = 30 * time.Millisecond
	t.Cleanup(func() { fillerAgain = old })
}

// While a slow answer is prepared the caller hears fillers in their own language, then the
// answer; nothing more is said once the answer is ready.
func TestFillersWhileWaiting(t *testing.T) {
	shortFillers(t)
	speech := &voicedSpeech{}
	h := NewHandler(speech, nil)
	h.EnableFillers(20 * time.Millisecond)
	assistant := &gatedAssistant{release: make(chan struct{})}
	respond := h.rtcResponder(&App{Assistant: assistant}, "")

	var ev events
	done := make(chan []byte)
	go func() {
		done <- respond(context.Background(), rtc.Turn{Audio: []byte("utterance"), Say: ev.say}, ev.emit)
	}()

	ev.waitSaid(t, 3) // the first filler and both waiting ones
	close(assistant.release)
	reply := <-done
	if !strings.Contains(string(reply), "12 units are free") {
		t.Fatalf("reply %q", reply)
	}
	time.Sleep(100 * time.Millisecond) // nothing more after the answer
	all, said := ev.snapshot()

	// Translated into the caller's language (ml-IN from the transcript), then voiced.
	want := []string{
		"[en-IN>ml-IN] " + fillersFirst[0],
		"[en-IN>ml-IN] " + fillersWaiting[0],
		"[en-IN>ml-IN] " + fillersWaiting[1],
	}
	if len(said) != 3 {
		t.Fatalf("said %q", said)
	}
	for i, text := range want {
		if said[i] != "voice:"+text {
			t.Fatalf("filler %d said %q, want %q", i, said[i], text)
		}
	}
	// The client sees transcript, the fillers' text, then the answer.
	var types []string
	for _, e := range all {
		switch e := e.(type) {
		case rtcTranscript:
			types = append(types, "transcript")
		case rtcFiller:
			if e.Type != "filler" || !strings.HasPrefix(e.Text, "[en-IN>ml-IN] ") {
				t.Fatalf("filler event %#v", e)
			}
			types = append(types, "filler")
		case rtcAnswer:
			types = append(types, "answer")
		}
	}
	if strings.Join(types, ",") != "transcript,filler,filler,filler,answer" {
		t.Fatalf("events %v", types)
	}
}

// A quick answer needs no filler, and none comes after it.
func TestNoFillerForQuickAnswer(t *testing.T) {
	shortFillers(t)
	h := NewHandler(&voicedSpeech{}, nil)
	h.EnableFillers(50 * time.Millisecond)
	var ev events
	h.rtcResponder(&App{Assistant: &fakeAssistant{result: liveDataResult()}}, "")(
		context.Background(), rtc.Turn{Audio: []byte("utterance"), Say: ev.say}, ev.emit)
	time.Sleep(150 * time.Millisecond)
	if _, said := ev.snapshot(); len(said) != 0 {
		t.Fatalf("said %q", said)
	}
}

// No fillers when turned off, for a written reply, or without audio.
func TestNoFillers(t *testing.T) {
	shortFillers(t)
	slow := &slowAssistant{delay: 120 * time.Millisecond}
	quiet := false
	for name, tc := range map[string]struct {
		after time.Duration
		turn  func(ev *events) rtc.Turn
	}{
		"off":           {0, func(ev *events) rtc.Turn { return rtc.Turn{Audio: []byte("u"), Say: ev.say} }},
		"written reply": {10 * time.Millisecond, func(ev *events) rtc.Turn { return rtc.Turn{Text: "hi", Speak: &quiet, Say: ev.say} }},
		"no audio":      {10 * time.Millisecond, func(ev *events) rtc.Turn { return rtc.Turn{Audio: []byte("u")} }},
	} {
		h := NewHandler(&voicedSpeech{}, nil)
		h.EnableFillers(tc.after)
		var ev events
		h.rtcResponder(&App{Assistant: slow}, "")(context.Background(), tc.turn(&ev), ev.emit)
		all, said := ev.snapshot()
		for _, e := range all {
			if _, ok := e.(rtcFiller); ok {
				t.Errorf("%s: filler event", name)
			}
		}
		if len(said) != 0 {
			t.Errorf("%s: said %q", name, said)
		}
	}
}

type slowAssistant struct{ delay time.Duration }

func (s *slowAssistant) Run(ctx context.Context, req chat.Request) (*chat.Result, error) {
	time.Sleep(s.delay)
	return liveDataResult(), nil
}

// Each question opens with a different filler; each filler is translated and voiced once
// per language, then reused.
func TestFillersVariedAndKept(t *testing.T) {
	shortFillers(t)
	fillerAgain = time.Hour // the first filler only
	speech := &voicedSpeech{}
	h := NewHandler(speech, nil)
	h.EnableFillers(10 * time.Millisecond)
	respond := h.rtcResponder(&App{Assistant: &slowAssistant{delay: 80 * time.Millisecond}}, "")

	var said []string
	for i := 0; i < len(fillersFirst)+1; i++ {
		var ev events
		respond(context.Background(), rtc.Turn{Audio: []byte("u"), Say: ev.say}, ev.emit)
		_, s := ev.snapshot()
		if len(s) != 1 {
			t.Fatalf("question %d: said %q", i, s)
		}
		said = append(said, s[0])
	}
	for i := range fillersFirst {
		if want := "voice:[en-IN>ml-IN] " + fillersFirst[i]; said[i] != want {
			t.Fatalf("question %d said %q, want %q", i, said[i], want)
		}
	}
	if said[len(fillersFirst)] != said[0] {
		t.Fatalf("fillers don't cycle: %q", said)
	}
	if n := speech.count("[en-IN>ml-IN] " + fillersFirst[0]); n != 1 {
		t.Fatalf("first filler voiced %d times, want once", n)
	}
}

// Speaking up (the turn's context ends) stops the fillers.
func TestFillersStopOnInterrupt(t *testing.T) {
	shortFillers(t)
	h := NewHandler(&voicedSpeech{}, nil)
	h.EnableFillers(10 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	assistant := &gatedAssistant{release: make(chan struct{})}
	var ev events
	done := make(chan []byte)
	go func() {
		done <- h.rtcResponder(&App{Assistant: assistant}, "")(ctx, rtc.Turn{Audio: []byte("u"), Say: ev.say}, ev.emit)
	}()
	ev.waitSaid(t, 1)
	cancel()
	if reply := <-done; reply != nil {
		t.Fatalf("interrupted turn replied %q", reply)
	}
	_, before := ev.snapshot()
	time.Sleep(100 * time.Millisecond)
	if _, after := ev.snapshot(); len(after) != len(before) {
		t.Fatalf("fillers went on after the interruption: %q", after)
	}
}
