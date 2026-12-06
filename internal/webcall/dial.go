package webcall

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log"
	"time"

	"github.com/pion/webrtc/v4"

	"aichatbot/internal/rtc"
)

// Outcomes of a call the agent places. They match package schedule's.
const (
	OutcomeAnswered    = "answered"    // the user picked up; the call is over
	OutcomeNoAnswer    = "no-answer"   // it rang out
	OutcomeDeclined    = "declined"    // the user turned it down
	OutcomeUnreachable = "unreachable" // offline, busy, or we are not connected
	OutcomeFailed      = "failed"
)

// inviteTimeout bounds the wait for the server to take an invite (call:ringing).
const inviteTimeout = 10 * time.Second

// DialResult is how a call the agent placed went.
type DialResult struct {
	Outcome string
	// CallID is the WebCall call, once the server started one.
	CallID string
	// Detail says why, e.g. "offline" or "no-answer".
	Detail string
}

// Dial calls the WebCall user userID. When they pick up, answered is called (it may be
// nil) and respond answers them, opening with its greeting turn. Dial returns when the
// call is over; cancelling ctx hangs up.
func (a *Agent) Dial(ctx context.Context, userID int64, respond rtc.Responder, answered func(callID string)) DialResult {
	if a.sessions.Full() {
		return DialResult{Outcome: OutcomeUnreachable, Detail: "all sessions in use"}
	}
	ref := newRef()
	c := &call{outgoing: true, ref: ref, respond: respond, onAnswered: answered, done: make(chan struct{})}
	a.mu.Lock()
	a.dials[ref] = c
	c.timer = time.AfterFunc(inviteTimeout, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.dials[ref] == c {
			delete(a.dials, ref)
			a.finishLocked(c, DialResult{Outcome: OutcomeUnreachable, Detail: "the WebCall server did not take the call"})
		}
	})
	a.mu.Unlock()

	if !a.send(map[string]any{"type": "call:invite", "to": userID, "media": "audio", "ref": ref}) {
		a.mu.Lock()
		delete(a.dials, ref)
		c.timer.Stop()
		a.finishLocked(c, DialResult{Outcome: OutcomeUnreachable, Detail: "not connected to WebCall"})
		a.mu.Unlock()
	}

	select {
	case <-c.done:
	case <-ctx.Done():
		a.mu.Lock()
		delete(a.dials, ref)
		id, session := c.id, c.session
		if id != "" && a.calls[id] == c {
			delete(a.calls, id)
			c.ended = true
		}
		a.finishLocked(c, DialResult{Outcome: OutcomeFailed, CallID: id, Detail: "cancelled"})
		a.mu.Unlock()
		if id != "" {
			a.send(map[string]any{"type": "call:hangup", "callId": id})
		}
		if session != nil {
			session.Close()
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return c.result
}

// ringing: the server took our invite and the user's phone is ringing.
func (a *Agent) ringing(m inbound) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.dials[m.Ref]
	if c == nil {
		// Not waiting any more (timed out or cancelled): don't leave it ringing.
		go a.send(map[string]any{"type": "call:hangup", "callId": m.CallID})
		return
	}
	delete(a.dials, m.Ref)
	c.timer.Stop()
	c.id, c.peer = m.CallID, m.Peer
	a.calls[c.id] = c
	// The server ends a call nobody answers (call:ended no-answer); this is a backstop.
	c.timer = time.AfterFunc(2*time.Minute, func() {
		a.mu.Lock()
		stale := a.calls[c.id] == c && !c.accepted
		if stale {
			delete(a.calls, c.id)
			c.ended = true
			a.finishLocked(c, DialResult{Outcome: OutcomeNoAnswer, CallID: c.id, Detail: "no answer"})
		}
		a.mu.Unlock()
		if stale {
			a.send(map[string]any{"type": "call:hangup", "callId": c.id})
		}
	})
	log.Printf("webcall: calling %q (call %s)", m.Peer.Name, m.CallID)
}

// inviteFailed: the server refused our invite (the user is offline, busy, ...).
func (a *Agent) inviteFailed(ref, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.dials[ref]
	if c == nil {
		return
	}
	delete(a.dials, ref)
	c.timer.Stop()
	outcome := OutcomeFailed
	switch reason {
	case "offline", "busy", "limit", "duplicate":
		outcome = OutcomeUnreachable
	}
	a.finishLocked(c, DialResult{Outcome: outcome, Detail: reason})
}

// accepted: the user picked up, so we send our offer.
func (a *Agent) accepted(callID string) {
	a.mu.Lock()
	c := a.calls[callID]
	if c == nil || !c.outgoing || c.accepted {
		a.mu.Unlock()
		return
	}
	c.accepted = true
	c.timer.Stop()
	iceServers := a.iceServers
	a.mu.Unlock()
	log.Printf("webcall: call %s: %q answered", callID, c.peer.Name)
	// Off the read loop: the answer cannot come before our offer, which is sent there.
	go a.sendOffer(c, iceServers)
}

// sendOffer starts the session of a call we placed and sends our offer.
func (a *Agent) sendOffer(c *call, iceServers []webrtc.ICEServer) {
	callID := c.id
	if c.onAnswered != nil {
		c.onAnswered(callID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s, offer, err := a.sessions.Dial(ctx, rtc.Options{
		App:         a.cfg.App,
		User:        c.peer.Name,
		Respond:     c.respond,
		ICEServers:  iceServers,
		Greet:       true,
		OnCandidate: func(cand webrtc.ICECandidateInit) { a.localCandidate(c, cand) },
		OnClose:     func(failed bool) { a.sessionClosed(c, failed) },
	})
	if err != nil {
		log.Printf("webcall: call %s: %v", callID, err)
		a.mu.Lock()
		live := a.calls[callID] == c
		if live {
			delete(a.calls, callID)
			c.ended = true
		}
		a.finishLocked(c, DialResult{Outcome: OutcomeFailed, CallID: callID, Detail: err.Error()})
		a.mu.Unlock()
		if live {
			a.send(map[string]any{"type": "call:hangup", "callId": callID, "reason": "failed"})
		}
		return
	}

	a.mu.Lock()
	if a.calls[callID] != c || c.ended { // hung up while we were dialing
		a.mu.Unlock()
		s.Close()
		return
	}
	c.session = s
	// The offer must go before our candidates; see offer.
	a.send(map[string]any{"type": "signal", "callId": callID, "data": signalData{Type: "offer", SDP: offer.SDP}})
	for _, cand := range c.local {
		a.sendCandidate(callID, cand)
	}
	c.local, c.answered = nil, true
	a.mu.Unlock()
	a.send(map[string]any{"type": "call:state", "callId": callID,
		"data": map[string]bool{"onHold": false, "micMuted": false, "camOff": true}})
}

// answer applies the user's answer to our offer.
func (a *Agent) answer(callID, sdp string) {
	a.mu.Lock()
	c := a.calls[callID]
	if c == nil || !c.outgoing || c.session == nil || c.remoteSet {
		a.mu.Unlock()
		return
	}
	s := c.session
	a.mu.Unlock()

	if err := s.SetAnswer(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}); err != nil {
		log.Printf("webcall: call %s: %v", callID, err)
		s.Close() // sessionClosed hangs up
		return
	}
	a.mu.Lock()
	c.remoteSet = true
	remote := c.remote
	c.remote = nil
	a.mu.Unlock()
	for _, cand := range remote {
		if err := s.AddICECandidate(cand); err != nil {
			log.Printf("webcall: call %s: add candidate: %v", callID, err)
		}
	}
}

// finishLocked settles a call we placed, once. Callers hold a.mu.
func (a *Agent) finishLocked(c *call, r DialResult) {
	if !c.outgoing || c.finished {
		return
	}
	if r.CallID == "" {
		r.CallID = c.id
	}
	c.finished, c.result = true, r
	close(c.done)
}

// endOutcome is how a call we placed went, given why the server ended it.
func endOutcome(c *call, reason string) DialResult {
	r := DialResult{CallID: c.id, Detail: reason}
	switch {
	case c.accepted:
		r.Outcome = OutcomeAnswered
	case reason == "no-answer":
		r.Outcome = OutcomeNoAnswer
	case reason == "declined":
		r.Outcome = OutcomeDeclined
	case reason == "disconnected":
		r.Outcome = OutcomeUnreachable
	default:
		r.Outcome = OutcomeFailed
	}
	return r
}

func newRef() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "dial-" + hex.EncodeToString(b)
}
