package webcall

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"aichatbot/internal/rtc"
)

// dialAgent runs an agent against a fake hub.
func dialAgent(t *testing.T) (*Agent, *hubConn) {
	t.Helper()
	fs := newFakeServer(t)
	fs.registered.Store(true)
	sessions, err := rtc.NewManager(rtc.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sessions.CloseAll)
	agent := New(Config{BaseURL: fs.srv.URL, Email: "ai@example.test", Password: "secret1", Name: "Rental Assistant", App: "irrl"},
		sessions, func(Peer) rtc.Responder { return nil })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = agent.Run(ctx) }()
	hub := fs.accept(t)
	// The hub has the socket a moment before the agent does: Dial in between is "not connected".
	waitUntil(t, "the agent connected", func() bool {
		agent.writeMu.Lock()
		defer agent.writeMu.Unlock()
		return agent.conn != nil
	})
	return agent, hub
}

// invite waits for the agent's call:invite and returns it.
func (h *hubConn) invite(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	waitUntil(t, "call:invite", func() bool {
		h.inbox.mu.Lock()
		defer h.inbox.mu.Unlock()
		for _, msg := range h.inbox.msgs {
			if msg["type"] == "call:invite" {
				m = msg
				return true
			}
		}
		return false
	})
	return m
}

// dial runs agent.Dial in the background.
func dial(agent *Agent, userID int64, respond rtc.Responder, answered func(string)) <-chan DialResult {
	out := make(chan DialResult, 1)
	go func() { out <- agent.Dial(context.Background(), userID, respond, answered) }()
	return out
}

func result(t *testing.T, ch <-chan DialResult) DialResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("Dial did not return")
		return DialResult{}
	}
}

// The agent calls a user: invite, ringing, the user answers, hears the greeting, hangs up.
func TestDialAnswered(t *testing.T) {
	agent, hub := dialAgent(t)
	var answeredID atomic.Value
	done := dial(agent, 7, func(ctx context.Context, turn rtc.Turn, emit func(any)) []byte {
		if turn.Opening {
			return toneWAV(0.6)
		}
		return nil
	}, func(callID string) { answeredID.Store(callID) })

	inv := hub.invite(t)
	if inv["to"] != float64(7) || inv["media"] != "audio" || inv["ref"] == "" {
		t.Fatalf("invite = %v", inv)
	}

	// The callee's browser, ready for the agent's offer.
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	b := &browser{pc: pc}
	if b.mic, err = webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU}, "audio", "mic"); err != nil {
		t.Fatal(err)
	}
	if _, err := pc.AddTrack(b.mic); err != nil {
		t.Fatal(err)
	}
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			packet, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			if len(packet.Payload) > 0 && packet.Payload[0] != 0xFF {
				b.voice.Add(1)
			}
		}
	})
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			hub.send(map[string]any{"type": "signal", "callId": "out-1", "data": map[string]any{"type": "candidate", "candidate": c.ToJSON()}})
		}
	})
	hub.bmu.Lock()
	hub.browsers["out-1"] = b
	hub.bmu.Unlock()

	hub.send(map[string]any{"type": "call:ringing", "ref": inv["ref"], "callId": "out-1", "media": "audio",
		"peer": map[string]any{"id": 7, "name": "Alice", "role": "client"}})
	hub.send(map[string]any{"type": "call:accepted", "callId": "out-1"})

	waitUntil(t, "the greeting", func() bool { return b.voice.Load() > 10 })
	if answeredID.Load() != "out-1" {
		t.Fatalf("answered callback got %v", answeredID.Load())
	}
	hub.send(map[string]any{"type": "call:ended", "callId": "out-1", "reason": "hangup"})
	if r := result(t, done); r.Outcome != OutcomeAnswered || r.CallID != "out-1" {
		t.Fatalf("result %+v", r)
	}
}

func TestDialNotAnswered(t *testing.T) {
	for reason, want := range map[string]string{"no-answer": OutcomeNoAnswer, "declined": OutcomeDeclined} {
		agent, hub := dialAgent(t)
		done := dial(agent, 7, nil, func(string) { t.Errorf("%s: answered", reason) })
		inv := hub.invite(t)
		hub.send(map[string]any{"type": "call:ringing", "ref": inv["ref"], "callId": "out-" + reason,
			"peer": map[string]any{"id": 7, "name": "Alice"}})
		hub.send(map[string]any{"type": "call:ended", "callId": "out-" + reason, "reason": reason})
		if r := result(t, done); r.Outcome != want || r.CallID != "out-"+reason {
			t.Errorf("%s: result %+v", reason, r)
		}
	}
}

func TestDialOffline(t *testing.T) {
	agent, hub := dialAgent(t)
	done := dial(agent, 7, nil, nil)
	inv := hub.invite(t)
	hub.send(map[string]any{"type": "call:failed", "ref": inv["ref"], "to": 7, "reason": "offline"})
	if r := result(t, done); r.Outcome != OutcomeUnreachable || r.Detail != "offline" {
		t.Fatalf("result %+v", r)
	}
}

// Cancelling a ringing call hangs it up.
func TestDialCancelled(t *testing.T) {
	agent, hub := dialAgent(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan DialResult, 1)
	go func() { done <- agent.Dial(ctx, 7, nil, nil) }()
	inv := hub.invite(t)
	hub.send(map[string]any{"type": "call:ringing", "ref": inv["ref"], "callId": "out-c", "peer": map[string]any{"id": 7}})
	waitUntil(t, "ringing", func() bool {
		agent.mu.Lock()
		defer agent.mu.Unlock()
		return agent.calls["out-c"] != nil
	})
	cancel()
	if r := result(t, done); r.Outcome != OutcomeFailed {
		t.Fatalf("result %+v", r)
	}
	waitForMsg(t, &hub.inbox, "call:hangup", "out-c")
}

func TestDialNotConnected(t *testing.T) {
	sessions, _ := rtc.NewManager(rtc.Config{})
	agent := New(Config{BaseURL: "http://127.0.0.1:1"}, sessions, nil)
	if r := agent.Dial(context.Background(), 7, nil, nil); r.Outcome != OutcomeUnreachable {
		t.Fatalf("result %+v", r)
	}
}
