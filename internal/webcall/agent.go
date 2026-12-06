// Package webcall puts the assistant on a WebCall server as a user people can call. It signs
// in as a company account (so it can take several calls at once), keeps the signaling
// WebSocket open, accepts every incoming call and answers the caller's WebRTC offer with an
// rtc session. Each call is its own session with its own conversation; the browsers need
// no change, since to them the assistant is one more company in the directory.
//
// Signaling follows the WebCall contract: call:incoming → call:accept → the caller's
// signal{offer} → our signal{answer}, ICE candidates trickled both ways as
// signal{candidate}, and call:hangup / call:ended to finish. The agent also places calls
// (Dial): call:invite → call:ringing → call:accepted → our signal{offer} → their answer.
package webcall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v4"

	"aichatbot/internal/rtc"
)

// Config says where the WebCall server is and which account the assistant uses.
type Config struct {
	// BaseURL is the WebCall server, e.g. http://localhost:8080. /api and /ws are under it.
	BaseURL string
	// Email and Password sign in to the assistant's account. If it does not exist yet it
	// is registered as a company named Name.
	Email, Password, Name string
	// App is the ai-chatbot app whose assistant answers the calls.
	App string
}

const (
	// offerTimeout ends an accepted call whose caller never sends an offer.
	offerTimeout = 30 * time.Second
	// pongWait is how long the server may stay silent; it pings every 25 s.
	pongWait  = 70 * time.Second
	writeWait = 10 * time.Second
	// maxBackoff caps the wait between reconnects.
	maxBackoff = 10 * time.Second
)

// ErrReplaced is returned by Run when another login to the same account took the session.
var ErrReplaced = errors.New("webcall: signed in elsewhere (session:replaced); not reconnecting")

// Agent is the assistant's presence on the WebCall server.
type Agent struct {
	cfg          Config
	sessions     *rtc.Manager
	newResponder func(caller Peer) rtc.Responder
	http         *http.Client

	writeMu sync.Mutex
	conn    *websocket.Conn

	mu         sync.Mutex
	calls      map[string]*call
	dials      map[string]*call // calls we placed that have no call id yet, by ref
	iceServers []webrtc.ICEServer
}

// call is one call the agent is on.
type call struct {
	id     string
	peer   Peer
	ended  bool                      // the server ended it; don't hang up again
	remote []webrtc.ICECandidateInit // caller's candidates that came before the offer
	local  []webrtc.ICECandidateInit // our candidates found before the answer was sent
	// answering is set when the offer arrives; answered once our answer is sent, after
	// which candidates go out at once.
	answering, answered bool
	// remoteSet is set once the session has the other side's description, so their
	// candidates can be added.
	remoteSet bool
	session   *rtc.Session
	timer     *time.Timer

	// Set on calls we place (Dial).
	outgoing bool
	ref      string
	respond  rtc.Responder
	// accepted is set when the user picks up.
	accepted   bool
	onAnswered func(callID string)
	finished   bool
	result     DialResult
	done       chan struct{}
}

// Peer is the other side of a call, as the WebCall server describes them.
type Peer struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

// New builds an agent. newResponder is called once per incoming call, with who is calling,
// and must return a fresh responder, so every caller gets a separate conversation.
func New(cfg Config, sessions *rtc.Manager, newResponder func(caller Peer) rtc.Responder) *Agent {
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return &Agent{
		cfg:          cfg,
		sessions:     sessions,
		newResponder: newResponder,
		http:         &http.Client{Timeout: 15 * time.Second},
		calls:        make(map[string]*call),
		dials:        make(map[string]*call),
	}
}

// Run signs in and serves calls until ctx ends, reconnecting with backoff when the
// connection drops. It returns ErrReplaced if the account is signed in elsewhere.
func (a *Agent) Run(ctx context.Context) error {
	backoff := time.Second
	for {
		connected, err := a.runOnce(ctx)
		if errors.Is(err, ErrReplaced) || ctx.Err() != nil {
			return err
		}
		if connected {
			backoff = time.Second
		}
		log.Printf("webcall: %v; reconnecting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// runOnce signs in, connects and serves until the connection ends. connected reports
// whether the WebSocket was opened.
func (a *Agent) runOnce(ctx context.Context) (connected bool, err error) {
	token, err := a.signIn(ctx)
	if err != nil {
		return false, err
	}
	a.loadICEServers(ctx, token)

	wsURL, err := a.wsURL(token)
	if err != nil {
		return false, err
	}
	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		if resp != nil {
			return false, fmt.Errorf("websocket: %s", resp.Status) // the URL has the token: don't print err
		}
		return false, errors.New("websocket: could not connect")
	}
	a.writeMu.Lock()
	a.conn = conn
	a.writeMu.Unlock()
	log.Printf("webcall: connected to %s as %s, answering for app %q", a.cfg.BaseURL, a.cfg.Email, a.cfg.App)

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	defer a.disconnected(conn)
	return true, a.serve(conn)
}

// serve reads the server's messages until the connection ends.
func (a *Agent) serve(conn *websocket.Conn) error {
	conn.SetReadLimit(1 << 20)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPingHandler(func(data string) error {
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(writeWait))
	})
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("connection lost: %w", err)
		}
		var m inbound
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		if m.Type == "session:replaced" {
			return ErrReplaced
		}
		a.handle(m)
	}
}

// inbound is every message the agent reads from the server.
type inbound struct {
	Type     string          `json:"type"`
	CallID   string          `json:"callId"`
	Peer     Peer            `json:"peer"`
	Ref      string          `json:"ref"`
	Media    string          `json:"media"`
	Reason   string          `json:"reason"`
	MaxCalls int             `json:"maxCalls"`
	Data     json.RawMessage `json:"data"`
}

// signalData is signal.data: an offer, answer or ICE candidate.
type signalData struct {
	Type      string                   `json:"type"`
	SDP       string                   `json:"sdp,omitempty"`
	Candidate *webrtc.ICECandidateInit `json:"candidate,omitempty"`
}

func (a *Agent) handle(m inbound) {
	switch m.Type {
	case "ready":
		log.Printf("webcall: ready, up to %d calls at once", m.MaxCalls)
	case "call:incoming":
		a.incoming(m)
	case "signal":
		var d signalData
		if err := json.Unmarshal(m.Data, &d); err != nil {
			return
		}
		switch d.Type {
		case "offer":
			a.offer(m.CallID, d.SDP)
		case "answer":
			a.answer(m.CallID, d.SDP)
		case "candidate":
			if d.Candidate != nil {
				a.candidate(m.CallID, *d.Candidate)
			}
		}
	case "call:ended":
		a.ended(m.CallID, m.Reason)
	case "call:ringing":
		a.ringing(m)
	case "call:failed":
		a.inviteFailed(m.Ref, m.Reason)
	case "call:accepted":
		a.accepted(m.CallID)
	}
	// presence, user:added, call:state and error need nothing from the assistant.
}

// incoming accepts a call, or rejects it when no session is free.
func (a *Agent) incoming(m inbound) {
	if a.sessions.Full() {
		log.Printf("webcall: rejecting call %s from %q: all sessions in use", m.CallID, m.Peer.Name)
		a.send(map[string]any{"type": "call:reject", "callId": m.CallID})
		return
	}
	c := &call{id: m.CallID, peer: m.Peer}
	c.timer = time.AfterFunc(offerTimeout, func() {
		a.mu.Lock()
		waiting := a.calls[c.id] == c && c.session == nil
		if waiting {
			delete(a.calls, c.id)
		}
		a.mu.Unlock()
		if waiting {
			log.Printf("webcall: call %s: no offer within %s", c.id, offerTimeout)
			a.send(map[string]any{"type": "call:hangup", "callId": c.id, "reason": "failed"})
		}
	})
	a.mu.Lock()
	a.calls[c.id] = c
	a.mu.Unlock()
	log.Printf("webcall: call %s from %q (%s, %s): accepting", m.CallID, m.Peer.Name, m.Peer.Role, m.Media)
	a.send(map[string]any{"type": "call:accept", "callId": m.CallID})
}

// offer answers the caller's offer with a new session for the call.
func (a *Agent) offer(callID, sdp string) {
	a.mu.Lock()
	c := a.calls[callID]
	iceServers := a.iceServers
	if c == nil || c.outgoing || c.session != nil || c.answering {
		a.mu.Unlock()
		return // unknown call, ours, or a second offer (WebCall never renegotiates)
	}
	c.answering = true
	a.mu.Unlock()
	c.timer.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s, answer, err := a.sessions.Create(ctx, webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: sdp}, rtc.Options{
		App:         a.cfg.App,
		User:        c.peer.Name,
		Respond:     a.newResponder(c.peer),
		ICEServers:  iceServers,
		Greet:       true,
		OnCandidate: func(cand webrtc.ICECandidateInit) { a.localCandidate(c, cand) },
		OnClose:     func(failed bool) { a.sessionClosed(c, failed) },
	})
	if err != nil {
		log.Printf("webcall: call %s: %v", callID, err)
		a.mu.Lock()
		if a.calls[callID] == c {
			delete(a.calls, callID)
		}
		a.mu.Unlock()
		a.send(map[string]any{"type": "call:hangup", "callId": callID, "reason": "failed"})
		return
	}

	a.mu.Lock()
	if a.calls[callID] != c || c.ended { // ended while we were answering
		a.mu.Unlock()
		s.Close()
		return
	}
	c.session, c.remoteSet = s, true
	remote := c.remote
	c.remote = nil
	// The answer must reach the caller before our candidates; sending under the lock
	// keeps localCandidate from slipping one in between.
	a.send(map[string]any{"type": "signal", "callId": callID, "data": signalData{Type: "answer", SDP: answer.SDP}})
	for _, cand := range c.local {
		a.sendCandidate(callID, cand)
	}
	c.local, c.answered = nil, true
	a.mu.Unlock()

	for _, cand := range remote {
		if err := s.AddICECandidate(cand); err != nil {
			log.Printf("webcall: call %s: add candidate: %v", callID, err)
		}
	}
	// The assistant has no camera; let the caller's UI show that.
	a.send(map[string]any{"type": "call:state", "callId": callID,
		"data": map[string]bool{"onHold": false, "micMuted": false, "camOff": true}})
	log.Printf("webcall: call %s: answered (session %s)", callID, s.ID)
}

// candidate adds one of the caller's ICE candidates, or keeps it until the offer.
func (a *Agent) candidate(callID string, cand webrtc.ICECandidateInit) {
	a.mu.Lock()
	c := a.calls[callID]
	if c == nil {
		a.mu.Unlock()
		return
	}
	s := c.session
	if s == nil || !c.remoteSet {
		c.remote = append(c.remote, cand)
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	if err := s.AddICECandidate(cand); err != nil {
		log.Printf("webcall: call %s: add candidate: %v", callID, err)
	}
}

// localCandidate signals one of our ICE candidates, after the answer.
func (a *Agent) localCandidate(c *call, cand webrtc.ICECandidateInit) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c.ended || a.calls[c.id] != c {
		return
	}
	if !c.answered {
		c.local = append(c.local, cand)
		return
	}
	a.sendCandidate(c.id, cand)
}

func (a *Agent) sendCandidate(callID string, cand webrtc.ICECandidateInit) {
	a.send(map[string]any{"type": "signal", "callId": callID, "data": signalData{Type: "candidate", Candidate: &cand}})
}

// ended closes the session of a call the server ended (the caller hung up or left).
func (a *Agent) ended(callID, reason string) {
	a.mu.Lock()
	c := a.calls[callID]
	var s *rtc.Session
	if c != nil {
		c.ended = true
		delete(a.calls, callID)
		c.timer.Stop()
		s = c.session
		if c.outgoing {
			a.finishLocked(c, endOutcome(c, reason))
		}
	}
	a.mu.Unlock()
	if c == nil {
		return
	}
	log.Printf("webcall: call %s ended (%s)", callID, reason)
	if s != nil {
		s.Close()
	}
}

// sessionClosed hangs up a call whose session ended on our side (connection failed).
func (a *Agent) sessionClosed(c *call, failed bool) {
	a.mu.Lock()
	live := !c.ended && a.calls[c.id] == c
	if live {
		c.ended = true
		delete(a.calls, c.id)
	}
	if c.outgoing {
		detail := "hung up"
		if failed {
			detail = "the connection failed"
		}
		a.finishLocked(c, DialResult{Outcome: OutcomeAnswered, CallID: c.id, Detail: detail})
	}
	a.mu.Unlock()
	if !live {
		return
	}
	msg := map[string]any{"type": "call:hangup", "callId": c.id}
	if failed {
		msg["reason"] = "failed"
	}
	a.send(msg)
}

// disconnected ends every call: the server does the same when our socket closes.
func (a *Agent) disconnected(conn *websocket.Conn) {
	a.writeMu.Lock()
	if a.conn == conn {
		a.conn = nil
	}
	a.writeMu.Unlock()
	_ = conn.Close()

	a.mu.Lock()
	var sessions []*rtc.Session
	for _, c := range a.calls {
		c.ended = true
		c.timer.Stop()
		if c.session != nil {
			sessions = append(sessions, c.session)
		}
		if c.outgoing {
			a.finishLocked(c, endOutcome(c, "disconnected"))
		}
	}
	for _, c := range a.dials {
		c.timer.Stop()
		a.finishLocked(c, DialResult{Outcome: OutcomeUnreachable, Detail: "lost the connection to WebCall"})
	}
	a.calls = make(map[string]*call)
	a.dials = make(map[string]*call)
	a.mu.Unlock()
	for _, s := range sessions {
		s.Close()
	}
}

// send writes one message; dropped when not connected. It reports whether it was sent.
func (a *Agent) send(msg any) bool {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	if a.conn == nil {
		return false
	}
	_ = a.conn.SetWriteDeadline(time.Now().Add(writeWait))
	if err := a.conn.WriteJSON(msg); err != nil {
		log.Printf("webcall: send: %v", err)
		_ = a.conn.Close() // the read loop notices and reconnects
		return false
	}
	return true
}

// ---- REST ----

// signIn logs in to the assistant's account, registering it as a company on first use.
func (a *Agent) signIn(ctx context.Context) (string, error) {
	var auth struct {
		Token string `json:"token"`
		User  struct {
			Role string `json:"role"`
		} `json:"user"`
	}
	status, err := a.post(ctx, "/api/auth/login", map[string]string{"email": a.cfg.Email, "password": a.cfg.Password}, &auth)
	if status == http.StatusUnauthorized {
		status, err = a.post(ctx, "/api/auth/register", map[string]string{
			"name": a.cfg.Name, "email": a.cfg.Email, "password": a.cfg.Password, "role": "company",
		}, &auth)
		if status == http.StatusConflict {
			return "", errors.New("sign-in: the account exists but WEBCALL_PASSWORD is wrong")
		}
		if err == nil {
			log.Printf("webcall: registered %s as company %q", a.cfg.Email, a.cfg.Name)
		}
	}
	if err != nil {
		return "", fmt.Errorf("sign-in: %w", err)
	}
	if auth.User.Role != "company" {
		log.Printf("webcall: warning: %s is a %q account, which takes only one call at a time; use a company account", a.cfg.Email, auth.User.Role)
	}
	return auth.Token, nil
}

// loadICEServers takes the STUN/TURN servers the WebCall server hands its browsers, so
// the assistant's side can traverse the same networks. On failure the rtc defaults stay.
func (a *Agent) loadICEServers(ctx context.Context, token string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.BaseURL+"/api/config", nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	var cfg struct {
		ICEServers []webrtc.ICEServer `json:"iceServers"`
	}
	if _, err := a.do(req, &cfg); err != nil {
		log.Printf("webcall: ICE config: %v (using WEBRTC_ICE_SERVERS)", err)
		return
	}
	a.mu.Lock()
	a.iceServers = cfg.ICEServers
	a.mu.Unlock()
}

func (a *Agent) post(ctx context.Context, path string, body, out any) (int, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.BaseURL+path, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	return a.do(req, out)
}

// do sends req and decodes a 2xx JSON body into out; otherwise it returns the server's
// {"error": "..."} message.
func (a *Agent) do(req *http.Request, out any) (int, error) {
	resp, err := a.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return resp.StatusCode, fmt.Errorf("%s %s: %s", req.Method, req.URL.Path, e.Error)
	}
	return resp.StatusCode, json.Unmarshal(body, out)
}

// wsURL is the signaling URL; it carries the token, so it is never logged.
func (a *Agent) wsURL(token string) (string, error) {
	u, err := url.Parse(a.cfg.BaseURL)
	if err != nil {
		return "", fmt.Errorf("WEBCALL_URL: %w", err)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("WEBCALL_URL must start with http:// or https://")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws"
	u.RawQuery = url.Values{"token": {token}}.Encode()
	return u.String(), nil
}
