package rtc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// testClient is a browser stand-in: a peer connection with a data channel and, optionally,
// a microphone track.
type testClient struct {
	pc     *webrtc.PeerConnection
	dc     *webrtc.DataChannel
	mic    *webrtc.TrackLocalStaticSample
	events chan map[string]any
	// voice counts reply packets that are not silence.
	voice atomic.Int32
}

func newTestClient(t *testing.T, withAudio bool) *testClient {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	c := &testClient{pc: pc, events: make(chan map[string]any, 64)}

	if c.dc, err = pc.CreateDataChannel("chat", nil); err != nil {
		t.Fatal(err)
	}
	c.dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		var event map[string]any
		if err := json.Unmarshal(msg.Data, &event); err == nil {
			c.events <- event
		}
	})

	if withAudio {
		// The client offers Opus first, as browsers do; the server must pick PCMU.
		if c.mic, err = webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU}, "mic", "client"); err != nil {
			t.Fatal(err)
		}
		if _, err := pc.AddTrack(c.mic); err != nil {
			t.Fatal(err)
		}
		pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			for {
				packet, _, err := track.ReadRTP()
				if err != nil {
					return
				}
				for _, b := range packet.Payload {
					if b != 0xFF {
						c.voice.Add(1)
						break
					}
				}
			}
		})
	}
	return c
}

// connect sends the client's offer to m and applies the answer.
func (c *testClient) connect(t *testing.T, m *Manager, app string, respond Responder) (*Session, error) {
	t.Helper()
	offer, err := c.pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(c.pc)
	if err := c.pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	s, answer, err := m.Create(context.Background(), *c.pc.LocalDescription(), Options{App: app, Respond: respond})
	if err != nil {
		return nil, err
	}
	if err := c.pc.SetRemoteDescription(*answer); err != nil {
		t.Fatal(err)
	}
	return s, nil
}

// waitFor returns the next event of type typ, skipping others.
func (c *testClient) waitFor(t *testing.T, typ string) map[string]any {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case event := <-c.events:
			if event["type"] == typ {
				return event
			}
		case <-timeout:
			t.Fatalf("no %q event", typ)
		}
	}
}

func (c *testClient) send(t *testing.T, msg any) {
	t.Helper()
	data, _ := json.Marshal(msg)
	if err := c.dc.SendText(string(data)); err != nil {
		t.Fatal(err)
	}
}

func newTestManager(t *testing.T, cfg Config) *Manager {
	t.Helper()
	m, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.CloseAll)
	return m
}

// echoResponder answers typed text with its session's name and the text, and an utterance
// with a short spoken tone.
func echoResponder(name string, turns *atomic.Int32) Responder {
	return func(ctx context.Context, turn Turn, emit func(any)) []byte {
		turns.Add(1)
		if turn.Audio != nil {
			pcm, rate, err := decodeWAV(turn.Audio)
			emit(map[string]any{"type": "heard", "samples": len(pcm), "rate": rate, "ok": err == nil})
			return encodeWAV(tone(0.5, 24000, 8000), 24000)
		}
		emit(map[string]any{"type": "answer", "text": name + ": " + turn.Text})
		return nil
	}
}

func TestSessionsAreSeparate(t *testing.T) {
	m := newTestManager(t, Config{})
	const clients = 3
	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("client-%d", i)
			var turns atomic.Int32
			c := newTestClient(t, false)
			s, err := c.connect(t, m, "irrl", echoResponder(name, &turns))
			if err != nil {
				t.Error(err)
				return
			}
			ready := c.waitFor(t, "ready")
			if ready["session_id"] != s.ID || ready["app"] != "irrl" || ready["audio"] != false {
				t.Errorf("%s: ready = %v, session %s", name, ready, s.ID)
			}
			for j := 0; j < 3; j++ {
				c.send(t, map[string]any{"type": "text", "text": fmt.Sprint(j)})
				// Each answer comes from this client's own responder, in order.
				if got, want := c.waitFor(t, "answer")["text"], fmt.Sprintf("%s: %d", name, j); got != want {
					t.Errorf("answer %q, want %q", got, want)
				}
			}
			if turns.Load() != 3 {
				t.Errorf("%s: %d turns", name, turns.Load())
			}
		}(i)
	}
	wg.Wait()

	ids := map[string]bool{}
	m.mu.Lock()
	for id := range m.sessions {
		ids[id] = true
	}
	m.mu.Unlock()
	if len(ids) != clients {
		t.Fatalf("%d sessions open, want %d", len(ids), clients)
	}
	for id := range ids {
		if !m.Close(id) {
			t.Fatalf("close %s", id)
		}
	}
	if m.Count() != 0 || m.Close("nope") {
		t.Fatalf("after closing: %d sessions", m.Count())
	}
}

func TestVoiceRoundTrip(t *testing.T) {
	m := newTestManager(t, Config{})
	var turns atomic.Int32
	c := newTestClient(t, true)
	if _, err := c.connect(t, m, "irrl", echoResponder("voice", &turns)); err != nil {
		t.Fatal(err)
	}
	if ready := c.waitFor(t, "ready"); ready["audio"] != true {
		t.Fatalf("ready = %v", ready)
	}

	// Speak for 0.6 s, then stay quiet so the pause ends the utterance.
	speech := encodeMulaw(append(tone(0.6, sampleRate, 8000), make([]int16, sampleRate)...))
	for len(speech) > 0 {
		n := min(samplesPerTick, len(speech))
		if err := c.mic.WriteSample(media.Sample{Data: speech[:n], Duration: frameDuration}); err != nil {
			t.Fatal(err)
		}
		speech = speech[n:]
		time.Sleep(frameDuration)
	}

	heard := c.waitFor(t, "heard")
	if heard["ok"] != true || heard["rate"] != float64(sampleRate) || heard["samples"].(float64) < 0.6*sampleRate {
		t.Fatalf("heard = %v", heard)
	}
	if state := c.waitFor(t, "state"); state["state"] != stateSpeaking {
		t.Fatalf("state = %v, want speaking", state)
	}
	if state := c.waitFor(t, "state"); state["state"] != stateListening {
		t.Fatalf("state = %v, want listening", state)
	}
	// 0.5 s of reply is 25 packets; allow for a few lost to timing.
	if got := c.voice.Load(); got < 20 {
		t.Fatalf("client got %d voice packets", got)
	}
	if turns.Load() != 1 {
		t.Fatalf("%d turns", turns.Load())
	}
}

func TestInterrupt(t *testing.T) {
	m := newTestManager(t, Config{})
	cancelled := make(chan struct{})
	c := newTestClient(t, false)
	_, err := c.connect(t, m, "irrl", func(ctx context.Context, turn Turn, emit func(any)) []byte {
		emit(map[string]any{"type": "started"})
		<-ctx.Done()
		close(cancelled)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "ready")
	c.send(t, map[string]any{"type": "text", "text": "a long question"})
	c.waitFor(t, "started")
	c.send(t, map[string]any{"type": "interrupt"})
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("turn not cancelled")
	}
	if state := c.waitFor(t, "state"); state["state"] != stateListening {
		t.Fatalf("state = %v", state)
	}
}

func TestBadMessages(t *testing.T) {
	m := newTestManager(t, Config{})
	var turns atomic.Int32
	c := newTestClient(t, false)
	if _, err := c.connect(t, m, "irrl", echoResponder("x", &turns)); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "ready")
	for _, msg := range []string{`not json`, `{"type":"dance"}`, `{"type":"text","text":"  "}`} {
		if err := c.dc.SendText(msg); err != nil {
			t.Fatal(err)
		}
		if event := c.waitFor(t, "error"); event["error"] == "" {
			t.Fatalf("%s: %v", msg, event)
		}
	}
	if turns.Load() != 0 {
		t.Fatalf("%d turns from bad messages", turns.Load())
	}
}

func TestMaxSessions(t *testing.T) {
	m := newTestManager(t, Config{MaxSessions: 1})
	var turns atomic.Int32
	if _, err := newTestClient(t, false).connect(t, m, "irrl", echoResponder("a", &turns)); err != nil {
		t.Fatal(err)
	}
	_, err := newTestClient(t, false).connect(t, m, "irrl", echoResponder("b", &turns))
	if !errors.Is(err, ErrTooManySessions) {
		t.Fatalf("second session: %v", err)
	}
}

func TestBadOffer(t *testing.T) {
	m := newTestManager(t, Config{})
	for _, offer := range []webrtc.SessionDescription{
		{Type: webrtc.SDPTypeAnswer, SDP: "v=0"},
		{Type: webrtc.SDPTypeOffer, SDP: "garbage"},
	} {
		if _, _, err := m.Create(context.Background(), offer, Options{App: "irrl"}); !errors.Is(err, ErrBadOffer) {
			t.Errorf("%v: %v", offer.Type, err)
		}
	}
	if m.Count() != 0 {
		t.Fatalf("%d sessions after bad offers", m.Count())
	}
}

func TestClientLeaving(t *testing.T) {
	m := newTestManager(t, Config{})
	var turns atomic.Int32
	c := newTestClient(t, false)
	if _, err := c.connect(t, m, "irrl", echoResponder("a", &turns)); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "ready")
	_ = c.pc.Close()
	deadline := time.Now().Add(40 * time.Second)
	for m.Count() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("session still open after the client left")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A session that could not be created never reports closing.
func TestFailedCreateSkipsOnClose(t *testing.T) {
	m := newTestManager(t, Config{})
	closed := make(chan bool, 1)
	_, _, err := m.Create(context.Background(), webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: "garbage"},
		Options{App: "irrl", OnClose: func(failed bool) { closed <- failed }})
	if !errors.Is(err, ErrBadOffer) {
		t.Fatal(err)
	}
	select {
	case <-closed:
		t.Fatal("OnClose called for a session that was never created")
	case <-time.After(300 * time.Millisecond):
	}
}

// speak sends seconds of loud voice from the client's microphone, then a second of quiet
// so the pause ends the utterance.
func (c *testClient) speak(t *testing.T, seconds float64) {
	t.Helper()
	pcm := encodeMulaw(append(tone(seconds, sampleRate, 8000), make([]int16, sampleRate)...))
	for len(pcm) > 0 {
		n := min(samplesPerTick, len(pcm))
		if err := c.mic.WriteSample(media.Sample{Data: pcm[:n], Duration: frameDuration}); err != nil {
			t.Fatal(err)
		}
		pcm = pcm[n:]
		time.Sleep(frameDuration)
	}
}

// waitState returns once the session reports state.
func (c *testClient) waitState(t *testing.T, state string) {
	t.Helper()
	for {
		if c.waitFor(t, "state")["state"] == state {
			return
		}
	}
}

// longResponder speaks a long reply to every spoken question, after telling the client how
// much audio the question had.
func longResponder(turns *atomic.Int32) Responder {
	return func(ctx context.Context, turn Turn, emit func(any)) []byte {
		turns.Add(1)
		pcm, _, _ := decodeWAV(turn.Audio)
		emit(map[string]any{"type": "heard", "samples": len(pcm)})
		return encodeWAV(tone(5, sampleRate, 8000), sampleRate)
	}
}

// Speaking up while the assistant talks stops it, and the new question is answered.
func TestBargeInWhileSpeaking(t *testing.T) {
	m := newTestManager(t, Config{})
	var turns atomic.Int32
	c := newTestClient(t, true)
	if _, err := c.connect(t, m, "irrl", longResponder(&turns)); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "ready")
	c.speak(t, 0.6)
	c.waitFor(t, "heard")
	c.waitState(t, stateSpeaking)

	start := time.Now()
	c.speak(t, 0.8)
	c.waitFor(t, "interrupted")
	c.waitFor(t, "heard")
	if turns.Load() != 2 {
		t.Fatalf("%d turns", turns.Load())
	}
	// The first reply (5 s) was cut short: the second one started well before it would have ended.
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("second answer after %s", elapsed)
	}
}

// Going on with a question while the assistant is still working on it replaces the
// question with the whole of it.
func TestBargeInWhileThinking(t *testing.T) {
	m := newTestManager(t, Config{})
	var turns atomic.Int32
	c := newTestClient(t, true)
	if _, err := c.connect(t, m, "irrl", func(ctx context.Context, turn Turn, emit func(any)) []byte {
		pcm, _, _ := decodeWAV(turn.Audio)
		emit(map[string]any{"type": "heard", "samples": len(pcm)})
		if turns.Add(1) == 1 {
			<-ctx.Done() // a slow answer
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "ready")
	c.speak(t, 0.6)
	first := c.waitFor(t, "heard")["samples"].(float64)
	c.speak(t, 0.6)
	c.waitFor(t, "interrupted")
	second := c.waitFor(t, "heard")["samples"].(float64)
	if second < first+0.6*sampleRate {
		t.Fatalf("second question has %.0f samples, the first %.0f: not joined", second, first)
	}
	c.waitState(t, stateListening)
}

// A typed question replaces the one being answered.
func TestBargeInTyped(t *testing.T) {
	m := newTestManager(t, Config{})
	c := newTestClient(t, false)
	asked := make(chan string, 4)
	if _, err := c.connect(t, m, "irrl", func(ctx context.Context, turn Turn, emit func(any)) []byte {
		asked <- turn.Text
		if turn.Text == "slow" {
			<-ctx.Done()
			return nil
		}
		emit(map[string]any{"type": "answer", "text": turn.Text})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "ready")
	c.send(t, map[string]any{"type": "text", "text": "slow"})
	<-asked
	c.send(t, map[string]any{"type": "text", "text": "quick"})
	c.waitFor(t, "interrupted")
	if got := c.waitFor(t, "answer")["text"]; got != "quick" {
		t.Fatalf("answer %v", got)
	}
}

// With HalfDuplex the caller waits: speaking while the assistant talks does nothing.
func TestHalfDuplex(t *testing.T) {
	m := newTestManager(t, Config{HalfDuplex: true})
	var turns atomic.Int32
	c := newTestClient(t, true)
	if _, err := c.connect(t, m, "irrl", longResponder(&turns)); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "ready")
	c.speak(t, 0.6)
	c.waitState(t, stateSpeaking)
	c.speak(t, 0.8)
	c.waitState(t, stateListening) // the whole reply played
	if turns.Load() != 1 {
		t.Fatalf("%d turns", turns.Load())
	}
}

// A call the assistant places: our offer, the client's answer, then voice and the greeting.
func TestDial(t *testing.T) {
	m := newTestManager(t, Config{})
	greeted := make(chan struct{}, 1)
	s, offer, err := m.Dial(context.Background(), Options{App: "irrl", Greet: true,
		Respond: func(ctx context.Context, turn Turn, emit func(any)) []byte {
			if turn.Opening {
				greeted <- struct{}{}
				return encodeWAV(tone(0.5, sampleRate, 8000), sampleRate)
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if offer.Type != webrtc.SDPTypeOffer {
		t.Fatalf("offer type %s", offer.Type)
	}

	client, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var voice atomic.Int32
	client.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			packet, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			if len(packet.Payload) > 0 && packet.Payload[0] != 0xFF {
				voice.Add(1)
			}
		}
	})
	if err := client.SetRemoteDescription(*offer); err != nil {
		t.Fatal(err)
	}
	answer, _ := client.CreateAnswer(nil)
	gathered := webrtc.GatheringCompletePromise(client)
	_ = client.SetLocalDescription(answer)
	<-gathered
	if err := s.SetAnswer(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: "x"}); err == nil {
		t.Fatal("an offer accepted as the answer")
	}
	if err := s.SetAnswer(*client.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-greeted:
	case <-time.After(10 * time.Second):
		t.Fatal("no greeting after the call connected")
	}
	deadline := time.Now().Add(5 * time.Second)
	for voice.Load() < 10 {
		if time.Now().After(deadline) {
			t.Fatalf("client heard %d voice packets", voice.Load())
		}
		time.Sleep(50 * time.Millisecond)
	}
}
