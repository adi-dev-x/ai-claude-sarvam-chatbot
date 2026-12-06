// Package rtc talks to clients over WebRTC: voice both ways on an audio track, and typed
// questions and JSON events on a data channel. Every client gets its own Session; the
// Manager creates them from SDP offers and closes them when the client leaves.
//
// The package knows nothing about Sarvam or Claude: a Responder answers each turn.
package rtc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/webrtc/v4"
)

var (
	// ErrTooManySessions is returned by Create when MaxSessions are open.
	ErrTooManySessions = errors.New("too many open sessions")
	// ErrBadOffer is returned by Create when the offer cannot be used.
	ErrBadOffer = errors.New("invalid offer")
	// ErrBadAnswer is returned by Session.SetAnswer when the answer cannot be used.
	ErrBadAnswer = errors.New("invalid answer")
)

// Config sets up the WebRTC transport.
type Config struct {
	// ICEServers are STUN/TURN servers offered to the server side of each connection.
	ICEServers []webrtc.ICEServer
	// PublicIP, when set, is advertised instead of the host's own addresses: use it when
	// the server sits behind 1:1 NAT (a cloud VM with a private address).
	PublicIP string
	// PortMin and PortMax limit the UDP ports used for media, to open them in a firewall.
	// Both 0 means any port.
	PortMin, PortMax uint16
	// MaxSessions caps the open sessions; 0 means no limit.
	MaxSessions int
	// ConnectTimeout closes a session whose client never connects.
	ConnectTimeout time.Duration
	// GatherTimeout bounds the wait for the server's ICE candidates when answering.
	GatherTimeout time.Duration
	// HalfDuplex makes callers wait: the microphone is ignored while the assistant is
	// answering or speaking, and typed questions queue. By default the caller can
	// interrupt by speaking up or asking something new (barge-in).
	HalfDuplex bool
}

// Options describe one session.
type Options struct {
	// App names the app the session answers for (shown in logs and the ready event).
	App string
	// User names who is calling, as the client said (shown in logs and the ready event).
	User string
	// Respond answers each turn. Give every session its own, so conversations stay apart.
	Respond Responder
	// ICEServers replaces Config.ICEServers for this session when not nil.
	ICEServers []webrtc.ICEServer
	// OnCandidate, when set, switches to trickle ICE: Create answers at once and each of the
	// server's candidates is passed here as it is found, for the caller to signal.
	// Without it, Create waits for gathering and the answer carries every candidate.
	OnCandidate func(webrtc.ICECandidateInit)
	// OnClose is called once when the session ends, in its own goroutine. failed is true
	// when the connection failed or never came up.
	OnClose func(failed bool)
	// Greet queues an opening turn (Turn.Opening) when the connection comes up, so the
	// assistant speaks first, as on a phone call.
	Greet bool
}

// Manager creates and tracks sessions. Safe for concurrent use.
type Manager struct {
	api *webrtc.API
	cfg Config

	mu       sync.Mutex
	sessions map[string]*Session
}

// NewManager builds the WebRTC stack: PCMU audio only, so every client sends and receives
// G.711, with the ports and public address from cfg.
func NewManager(cfg Config) (*Manager, error) {
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 30 * time.Second
	}
	if cfg.GatherTimeout <= 0 {
		cfg.GatherTimeout = 5 * time.Second
	}

	media := &webrtc.MediaEngine{}
	if err := media.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU, ClockRate: sampleRate, Channels: 1},
		PayloadType:        0,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, fmt.Errorf("register PCMU: %w", err)
	}
	interceptors := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(media, interceptors); err != nil {
		return nil, fmt.Errorf("register interceptors: %w", err)
	}

	settings := webrtc.SettingEngine{}
	if cfg.PortMin != 0 || cfg.PortMax != 0 {
		if err := settings.SetEphemeralUDPPortRange(cfg.PortMin, cfg.PortMax); err != nil {
			return nil, fmt.Errorf("UDP port range %d-%d: %w", cfg.PortMin, cfg.PortMax, err)
		}
	}
	if cfg.PublicIP != "" {
		if err := settings.SetICEAddressRewriteRules(webrtc.ICEAddressRewriteRule{
			External:        []string{cfg.PublicIP},
			AsCandidateType: webrtc.ICECandidateTypeHost,
		}); err != nil {
			return nil, fmt.Errorf("public IP %s: %w", cfg.PublicIP, err)
		}
	}

	return &Manager{
		api: webrtc.NewAPI(
			webrtc.WithMediaEngine(media),
			webrtc.WithInterceptorRegistry(interceptors),
			webrtc.WithSettingEngine(settings),
		),
		cfg:      cfg,
		sessions: make(map[string]*Session),
	}, nil
}

// Create answers a client's offer with a new session. ctx bounds only the answering; the
// session lives until the client leaves or Close is called. See Options.OnCandidate for
// how the server's ICE candidates reach the client.
func (m *Manager) Create(ctx context.Context, offer webrtc.SessionDescription, opts Options) (*Session, *webrtc.SessionDescription, error) {
	if offer.Type != webrtc.SDPTypeOffer || offer.SDP == "" {
		return nil, nil, fmt.Errorf("%w: expected an SDP offer", ErrBadOffer)
	}
	return m.open(ctx, &offer, opts)
}

// Dial starts a session from our side, for a call the assistant places: it returns our
// offer (audio only), and the client's answer goes to Session.SetAnswer. ICE candidates
// work as for Create.
func (m *Manager) Dial(ctx context.Context, opts Options) (*Session, *webrtc.SessionDescription, error) {
	return m.open(ctx, nil, opts)
}

// open reserves a slot and creates the session: answering offer, or making an offer when
// offer is nil.
func (m *Manager) open(ctx context.Context, offer *webrtc.SessionDescription, opts Options) (*Session, *webrtc.SessionDescription, error) {
	id, err := newSessionID()
	if err != nil {
		return nil, nil, err
	}

	// Reserve the slot first so concurrent offers cannot pass the limit.
	m.mu.Lock()
	if m.cfg.MaxSessions > 0 && len(m.sessions) >= m.cfg.MaxSessions {
		m.mu.Unlock()
		return nil, nil, ErrTooManySessions
	}
	m.sessions[id] = nil
	m.mu.Unlock()

	s, answer, err := m.create(ctx, id, offer, opts)
	m.mu.Lock()
	_, reserved := m.sessions[id]
	gone := err == nil && (!reserved || s.ctx.Err() != nil) // closed while answering
	if err != nil || gone {
		delete(m.sessions, id)
	} else {
		m.sessions[id] = s
	}
	m.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	if gone {
		s.Close()
		return nil, nil, errors.New("session closed while connecting")
	}
	return s, answer, nil
}

func (m *Manager) create(ctx context.Context, id string, offer *webrtc.SessionDescription, opts Options) (*Session, *webrtc.SessionDescription, error) {
	iceServers := m.cfg.ICEServers
	if opts.ICEServers != nil {
		iceServers = opts.ICEServers
	}
	pc, err := m.api.NewPeerConnection(webrtc.Configuration{ICEServers: iceServers})
	if err != nil {
		return nil, nil, fmt.Errorf("new peer connection: %w", err)
	}
	sessionCtx, cancel := context.WithCancel(context.Background())
	s := &Session{
		ID:           id,
		App:          opts.App,
		User:         opts.User,
		pc:           pc,
		respond:      opts.Respond,
		onEnd:        opts.OnClose,
		ctx:          sessionCtx,
		cancel:       cancel,
		turns:        make(chan Turn, maxQueuedTurns),
		allowBargeIn: !m.cfg.HalfDuplex,
		onClose:      m.remove,
		createdAt:    time.Now(),
	}
	fail := func(err error) (*Session, *webrtc.SessionDescription, error) {
		// Use up closeOnce: the session never existed, so the "closed" state change
		// must not run its close hooks (Options.OnClose would hang up a live call).
		s.closeOnce.Do(func() {})
		cancel()
		_ = pc.Close()
		return nil, nil, err
	}

	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Printf("rtc %s: %s", id, state)
		switch state {
		case webrtc.PeerConnectionStateConnected:
			if !s.connected.Swap(true) && opts.Greet {
				s.enqueue(Turn{Opening: true})
			}
		case webrtc.PeerConnectionStateFailed:
			s.failed.Store(true)
			s.Close()
		case webrtc.PeerConnectionStateClosed:
			s.Close()
		}
	})
	if opts.OnCandidate != nil {
		pc.OnICECandidate(func(c *webrtc.ICECandidate) {
			if c != nil && s.ctx.Err() == nil {
				opts.OnCandidate(c.ToJSON())
			}
		})
	}
	pc.OnDataChannel(s.onDataChannel)
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if track.Kind() == webrtc.RTPCodecTypeAudio {
			s.listen(track)
		}
	})

	if offer != nil {
		if err := pc.SetRemoteDescription(*offer); err != nil {
			return fail(fmt.Errorf("%w: %v", ErrBadOffer, err))
		}
	}

	// Send audio if the client offered an audio section (a text-only client opens just a
	// data channel), and always on a call we place.
	if offer == nil || offersAudio(pc) {
		track, err := webrtc.NewTrackLocalStaticSample(
			webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU, ClockRate: sampleRate, Channels: 1},
			"assistant", "assistant-"+id)
		if err != nil {
			return fail(fmt.Errorf("new audio track: %w", err))
		}
		sender, err := pc.AddTrack(track)
		if err != nil {
			return fail(fmt.Errorf("add audio track: %w", err))
		}
		s.out = track
		go drainRTCP(sender)
	}

	var local webrtc.SessionDescription
	if offer != nil {
		local, err = pc.CreateAnswer(nil)
		if err != nil {
			return fail(fmt.Errorf("%w: %v", ErrBadOffer, err))
		}
	} else if local, err = pc.CreateOffer(nil); err != nil {
		return fail(fmt.Errorf("create offer: %w", err))
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(local); err != nil {
		return fail(fmt.Errorf("set local description: %w", err))
	}
	if opts.OnCandidate == nil {
		gatherCtx, stop := context.WithTimeout(ctx, m.cfg.GatherTimeout)
		defer stop()
		select {
		case <-gathered:
		case <-gatherCtx.Done():
			// Go with the candidates found so far; host candidates come first.
			if ctx.Err() != nil {
				return fail(ctx.Err())
			}
			log.Printf("rtc %s: ICE gathering timed out; answering with partial candidates", id)
		}
	}

	go s.work()
	if s.out != nil {
		go s.send()
	}
	time.AfterFunc(m.cfg.ConnectTimeout, func() {
		if !s.connected.Load() {
			log.Printf("rtc %s: client did not connect within %s", id, m.cfg.ConnectTimeout)
			s.failed.Store(true)
			s.Close()
		}
	})
	log.Printf("rtc %s: session opened for app %q, user %q (audio=%t, outgoing=%t)", id, opts.App, opts.User, s.out != nil, offer == nil)
	return s, pc.LocalDescription(), nil
}

// Close closes the session with id; false when there is none.
func (m *Manager) Close(id string) bool {
	m.mu.Lock()
	s, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		return false
	}
	if s == nil { // still answering its offer: drop the reservation, create discards it
		m.mu.Lock()
		delete(m.sessions, id)
		m.mu.Unlock()
		return true
	}
	s.Close()
	return true
}

// Full reports whether MaxSessions are open, so a new session would be refused.
func (m *Manager) Full() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg.MaxSessions > 0 && len(m.sessions) >= m.cfg.MaxSessions
}

// Count returns the number of open sessions.
func (m *Manager) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// CloseAll closes every session, e.g. on shutdown.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	sessions := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		if s != nil {
			sessions = append(sessions, s)
		}
	}
	m.mu.Unlock()
	for _, s := range sessions {
		s.Close()
	}
}

func (m *Manager) remove(s *Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessions[s.ID] == s {
		delete(m.sessions, s.ID)
	}
}

// offersAudio reports whether the remote offer has an audio section.
func offersAudio(pc *webrtc.PeerConnection) bool {
	for _, t := range pc.GetTransceivers() {
		if t.Kind() == webrtc.RTPCodecTypeAudio {
			return true
		}
	}
	return false
}

// drainRTCP reads the client's RTCP reports so the interceptors keep working.
func drainRTCP(sender *webrtc.RTPSender) {
	buf := make([]byte, 1500)
	for {
		if _, _, err := sender.Read(buf); err != nil {
			return
		}
	}
}

func newSessionID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("session id: %w", err)
	}
	return hex.EncodeToString(b), nil
}
