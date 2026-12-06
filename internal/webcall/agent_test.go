package webcall

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"aichatbot/internal/rtc"
)

// fakeServer stands in for the WebCall server: auth, ICE config and the /ws socket. The
// test itself plays the hub, reading what the agent sends and sending it messages.
type fakeServer struct {
	srv        *httptest.Server
	registered atomic.Bool
	logins     atomic.Int32
	conns      chan *websocket.Conn
}

func newFakeServer(t *testing.T) *fakeServer {
	f := &fakeServer{conns: make(chan *websocket.Conn, 4)}
	reply := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	auth := map[string]any{"token": "tok", "user": map[string]any{"id": 99, "role": "company"}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		f.logins.Add(1)
		if !f.registered.Load() {
			reply(w, http.StatusUnauthorized, map[string]string{"error": "incorrect email or password"})
			return
		}
		reply(w, http.StatusOK, auth)
	})
	mux.HandleFunc("POST /api/auth/register", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["role"] != "company" || in["name"] != "AI Assistant" {
			reply(w, http.StatusBadRequest, map[string]string{"error": "bad register"})
			return
		}
		f.registered.Store(true)
		reply(w, http.StatusCreated, auth)
	})
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			reply(w, http.StatusUnauthorized, map[string]string{"error": "no token"})
			return
		}
		reply(w, http.StatusOK, map[string]any{"iceServers": []any{}})
	})
	upgrader := websocket.Upgrader{}
	mux.HandleFunc("GET /ws", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "tok" {
			reply(w, http.StatusUnauthorized, map[string]string{"error": "invalid token"})
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			f.conns <- conn
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// hubConn is the server's end of the agent's socket. A router hands the agent's answers
// and candidates to each call's browser and keeps every other message in the inbox.
type hubConn struct {
	t     *testing.T
	conn  *websocket.Conn
	mu    sync.Mutex
	inbox inbox

	bmu      sync.Mutex
	browsers map[string]*browser
}

func (f *fakeServer) accept(t *testing.T) *hubConn {
	t.Helper()
	select {
	case conn := <-f.conns:
		h := &hubConn{t: t, conn: conn, browsers: map[string]*browser{}}
		go h.route()
		h.send(map[string]any{"type": "ready", "maxCalls": 10})
		return h
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not connect")
		return nil
	}
}

func (h *hubConn) send(m map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.conn.WriteJSON(m); err != nil {
		h.t.Logf("hub send: %v", err)
	}
}

// browser is a caller, doing what web/src/lib/callManager.js does.
type browser struct {
	pc    *webrtc.PeerConnection
	mic   *webrtc.TrackLocalStaticSample
	voice atomic.Int32 // reply packets that are not silence
}

// call places a call the way the WebCall frontend does: after call:accepted it offers
// and trickles its candidates through the hub.
func (h *hubConn) call(t *testing.T, callID string, video bool) *browser {
	t.Helper()
	h.send(map[string]any{"type": "call:incoming", "callId": callID, "media": "audio",
		"peer": map[string]any{"id": 1, "name": "Alice", "role": "client"}})
	waitForMsg(t, &h.inbox, "call:accept", callID)

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	b := &browser{pc: pc}
	h.bmu.Lock()
	h.browsers[callID] = b
	h.bmu.Unlock()
	if b.mic, err = webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU}, "audio", "mic"); err != nil {
		t.Fatal(err)
	}
	if _, err := pc.AddTrack(b.mic); err != nil {
		t.Fatal(err)
	}
	if video {
		// A video call. The assistant rejects the video section (it has no camera); a
		// browser stops that transceiver, but a Pion sendrecv one would refuse the answer,
		// so offer it receive-only, as callManager.js does without a camera.
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo,
			webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			packet, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			for _, v := range packet.Payload {
				if v != 0xFF {
					b.voice.Add(1)
					break
				}
			}
		}
	})
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			h.send(map[string]any{"type": "signal", "callId": callID, "data": map[string]any{"type": "candidate", "candidate": c.ToJSON()}})
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	h.send(map[string]any{"type": "signal", "callId": callID, "data": map[string]any{"type": "offer", "sdp": offer.SDP}})
	return b
}

// inbox keeps the agent's non-signal messages for the test to look up.
type inbox struct {
	mu   sync.Mutex
	msgs []map[string]any
}

func (i *inbox) add(m map[string]any) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.msgs = append(i.msgs, m)
}

func (i *inbox) find(typ, callID string) map[string]any {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, m := range i.msgs {
		if m["type"] == typ && m["callId"] == callID {
			return m
		}
	}
	return nil
}

// route reads what the agent sends until the socket closes.
func (h *hubConn) route() {
	pending := map[string][]webrtc.ICECandidateInit{}
	for {
		var m map[string]any
		if err := h.conn.ReadJSON(&m); err != nil {
			return
		}
		id, _ := m["callId"].(string)
		h.bmu.Lock()
		b := h.browsers[id]
		h.bmu.Unlock()
		data, _ := m["data"].(map[string]any)
		if m["type"] != "signal" || b == nil {
			h.inbox.add(m)
			continue
		}
		switch data["type"] {
		case "offer": // a call the agent placed: answer it, as the callee's browser does
			if err := b.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: data["sdp"].(string)}); err != nil {
				h.t.Errorf("call %s: set offer: %v", id, err)
				continue
			}
			answer, err := b.pc.CreateAnswer(nil)
			if err != nil {
				h.t.Errorf("call %s: create answer: %v", id, err)
				continue
			}
			_ = b.pc.SetLocalDescription(answer)
			go h.send(map[string]any{"type": "signal", "callId": id, "data": map[string]any{"type": "answer", "sdp": answer.SDP}})
		case "answer":
			if err := b.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: data["sdp"].(string)}); err != nil {
				h.t.Errorf("call %s: set answer: %v", id, err)
			}
			for _, c := range pending[id] {
				_ = b.pc.AddICECandidate(c)
			}
			delete(pending, id)
		case "candidate":
			raw, _ := json.Marshal(data["candidate"])
			var c webrtc.ICECandidateInit
			_ = json.Unmarshal(raw, &c)
			if b.pc.RemoteDescription() == nil {
				h.t.Errorf("call %s: candidate before answer", id)
				pending[id] = append(pending[id], c)
				continue
			}
			_ = b.pc.AddICECandidate(c)
		}
	}
}

func waitForMsg(t *testing.T, in *inbox, typ, callID string) map[string]any {
	t.Helper()
	var m map[string]any
	waitUntil(t, typ+" for "+callID, func() bool { m = in.find(typ, callID); return m != nil })
	return m
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// toneWAV is seconds of a 440 Hz tone as an 8 kHz WAV.
func toneWAV(seconds float64) []byte {
	pcm := make([]int16, int(seconds*8000))
	for i := range pcm {
		pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/8000))
	}
	var buf bytes.Buffer
	w := func(v any) { _ = binary.Write(&buf, binary.LittleEndian, v) }
	buf.WriteString("RIFF")
	w(uint32(36 + 2*len(pcm)))
	buf.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(8000), uint32(16000), uint16(2), uint16(16)} {
		w(v) // fmt chunk: PCM, mono, 8 kHz, 16-bit
	}
	buf.WriteString("data")
	w(uint32(2 * len(pcm)))
	w(pcm)
	return buf.Bytes()
}

// speak sends 0.6 s of tone then a second of quiet, paced like a microphone.
func (b *browser) speak(t *testing.T) {
	t.Helper()
	pcm := make([]byte, 0, 12800)
	for i := 0; i < 4800; i++ {
		v := int16(8000 * math.Sin(2*math.Pi*440*float64(i)/8000))
		pcm = append(pcm, mulaw(v))
	}
	for i := 0; i < 8000; i++ {
		pcm = append(pcm, 0xFF)
	}
	for len(pcm) > 0 {
		n := min(160, len(pcm))
		if err := b.mic.WriteSample(media.Sample{Data: pcm[:n], Duration: 20 * time.Millisecond}); err != nil {
			t.Fatal(err)
		}
		pcm = pcm[n:]
		time.Sleep(20 * time.Millisecond)
	}
}

// mulaw is G.711 μ-law encoding (the same as package rtc's).
func mulaw(s int16) byte {
	sample, sign := int(s), 0
	if sample < 0 {
		sample, sign = -sample, 0x80
	}
	sample = min(sample, 32635) + 0x84
	exponent := 7
	for mask := 0x4000; sample&mask == 0 && exponent > 0; mask >>= 1 {
		exponent--
	}
	return ^byte(sign | exponent<<4 | (sample>>(exponent+3))&0x0F)
}

func TestAgentCalls(t *testing.T) {
	fs := newFakeServer(t)
	sessions, err := rtc.NewManager(rtc.Config{MaxSessions: 10})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sessions.CloseAll)

	// Each call gets a new responder: it greets, then answers each utterance with a tone
	// and reports which conversation heard it.
	var made atomic.Int32
	heard := make(chan int32, 8)
	agent := New(Config{BaseURL: fs.srv.URL, Email: "ai@example.test", Password: "secret1", Name: "AI Assistant", App: "irrl"},
		sessions, func(Peer) rtc.Responder {
			n := made.Add(1)
			return func(ctx context.Context, turn rtc.Turn, emit func(any)) []byte {
				switch {
				case turn.Opening:
					return toneWAV(0.4)
				case turn.Audio != nil:
					heard <- n
					return toneWAV(0.4)
				}
				return nil
			}
		})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()

	hub := fs.accept(t)
	if !fs.registered.Load() {
		t.Fatal("the agent did not register its account")
	}

	// Two callers at once, one of them on a video call.
	a := hub.call(t, "call-a", false)
	b := hub.call(t, "call-b", true)
	other := &hub.inbox

	for _, id := range []string{"call-a", "call-b"} {
		state := waitForMsg(t, other, "call:state", id)
		if data := state["data"].(map[string]any); data["camOff"] != true {
			t.Fatalf("%s: call:state %v", id, state)
		}
	}
	// Both hear the greeting.
	waitUntil(t, "greetings", func() bool { return a.voice.Load() >= 15 && b.voice.Load() >= 15 })
	if sessions.Count() != 2 || made.Load() != 2 {
		t.Fatalf("%d sessions, %d responders; want 2 each", sessions.Count(), made.Load())
	}
	time.Sleep(500 * time.Millisecond) // let the greetings finish

	// Each caller's question goes to its own conversation.
	before := a.voice.Load()
	a.speak(t)
	b.speak(t)
	got := map[int32]bool{}
	for len(got) < 2 {
		select {
		case n := <-heard:
			got[n] = true
		case <-time.After(10 * time.Second):
			t.Fatalf("conversations that heard a question: %v", got)
		}
	}
	waitUntil(t, "reply audio", func() bool { return a.voice.Load() >= before+15 })

	// The caller hangs up: that session closes, the other stays.
	hub.send(map[string]any{"type": "call:ended", "callId": "call-a", "reason": "hangup", "by": 1})
	waitUntil(t, "call-a closed", func() bool { return sessions.Count() == 1 })

	// The socket drops: every call ends, and the agent signs in and connects again.
	logins := fs.logins.Load()
	_ = hub.conn.Close()
	waitUntil(t, "all sessions closed", func() bool { return sessions.Count() == 0 })
	hub2 := fs.accept(t)
	if fs.logins.Load() <= logins {
		t.Fatal("did not sign in again before reconnecting")
	}

	// Signed in elsewhere: the agent stops for good.
	hub2.send(map[string]any{"type": "session:replaced"})
	select {
	case err := <-done:
		if !errors.Is(err, ErrReplaced) {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("agent kept running after session:replaced")
	}
}

func TestAgentRejectsWhenFull(t *testing.T) {
	fs := newFakeServer(t)
	fs.registered.Store(true)
	sessions, err := rtc.NewManager(rtc.Config{MaxSessions: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sessions.CloseAll)
	agent := New(Config{BaseURL: fs.srv.URL, Email: "ai@example.test", Password: "secret1", Name: "AI Assistant", App: "irrl"},
		sessions, func(Peer) rtc.Responder {
			return func(context.Context, rtc.Turn, func(any)) []byte { return nil }
		})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = agent.Run(ctx) }()
	hub := fs.accept(t)

	hub.call(t, "call-a", false)
	other := &hub.inbox
	waitUntil(t, "first session", func() bool { return sessions.Count() == 1 })

	hub.send(map[string]any{"type": "call:incoming", "callId": "call-b", "media": "audio",
		"peer": map[string]any{"id": 2, "name": "Bob", "role": "client"}})
	waitForMsg(t, other, "call:reject", "call-b")
}

func TestAgentUnknownSignals(t *testing.T) {
	fs := newFakeServer(t)
	fs.registered.Store(true)
	sessions, _ := rtc.NewManager(rtc.Config{})
	t.Cleanup(sessions.CloseAll)
	agent := New(Config{BaseURL: fs.srv.URL, Email: "e", Password: "p", Name: "AI Assistant", App: "irrl"},
		sessions, func(Peer) rtc.Responder { return nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = agent.Run(ctx) }()
	hub := fs.accept(t)

	// Signals for calls the agent is not on, junk and unknown types are ignored.
	hub.send(map[string]any{"type": "signal", "callId": "nope", "data": map[string]any{"type": "offer", "sdp": "v=0"}})
	hub.send(map[string]any{"type": "signal", "callId": "nope", "data": "junk"})
	hub.send(map[string]any{"type": "presence", "userId": 3, "status": "online"})
	hub.send(map[string]any{"type": "call:ended", "callId": "nope"})
	// A bad offer for a real call is hung up as failed.
	hub.send(map[string]any{"type": "call:incoming", "callId": "c", "peer": map[string]any{"id": 1}})
	waitForMsg(t, &hub.inbox, "call:accept", "c")
	hub.send(map[string]any{"type": "signal", "callId": "c", "data": map[string]any{"type": "offer", "sdp": "garbage"}})
	if m := waitForMsg(t, &hub.inbox, "call:hangup", "c"); m["reason"] != "failed" {
		t.Fatalf("hangup %v", m)
	}
	if sessions.Count() != 0 {
		t.Fatalf("%d sessions", sessions.Count())
	}
}

func TestWSURL(t *testing.T) {
	for base, want := range map[string]string{
		"http://localhost:8080":       "ws://localhost:8080/ws?token=a+b%2Fc",
		"https://call.example.com/x/": "wss://call.example.com/x/ws?token=a+b%2Fc",
	} {
		got, err := New(Config{BaseURL: base}, nil, nil).wsURL("a b/c")
		if err != nil || got != want {
			t.Errorf("%s: %q, %v", base, got, err)
		}
	}
	if _, err := New(Config{BaseURL: "ftp://x"}, nil, nil).wsURL("t"); err == nil {
		t.Error("ftp accepted")
	}
}
