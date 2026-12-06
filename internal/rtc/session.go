package rtc

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// Turn is one question from the client: a spoken utterance or typed text.
type Turn struct {
	// Audio is the utterance as a WAV file (8 kHz mono); nil for typed text.
	Audio []byte
	// Text is the typed question; empty for audio.
	Text string
	// Speak is the client's choice of a spoken reply; nil when it did not say.
	Speak *bool
	// Opening marks the turn queued when a call connects with Options.Greet: no question,
	// the assistant speaks first.
	Opening bool
	// Say plays speech (a WAV file) right away, while the answer is still being prepared:
	// "one moment, let me check" instead of silence. The reply the responder returns is
	// played after it. Barge-in stops it like any reply. Nil when the session sends no
	// audio. Safe to call from another goroutine until the responder returns.
	Say func(speech []byte)

	pcm []int16 // Audio as samples, kept in case the caller goes on with the question
}

// Responder answers one turn. It reports progress and the answer to the client through
// emit (each event is sent as JSON on the data channel) and returns the spoken reply as a
// WAV file, or nil for none. ctx is cancelled when the client interrupts or leaves.
type Responder func(ctx context.Context, turn Turn, emit func(event any)) (speech []byte)

// Client messages on the data channel.
type clientMessage struct {
	Type  string `json:"type"` // "text" or "interrupt"
	Text  string `json:"text,omitempty"`
	Speak *bool  `json:"speak,omitempty"`
}

// Server events on the data channel. The responder adds its own ("transcript", "answer").
type (
	readyEvent struct {
		Type      string `json:"type"` // "ready"
		SessionID string `json:"session_id"`
		User      string `json:"user,omitempty"`
		App       string `json:"app"`
		Audio     bool   `json:"audio"` // the session carries voice
	}
	stateEvent struct {
		Type  string `json:"type"`  // "state"
		State string `json:"state"` // listening, hearing, thinking or speaking
	}
	// interruptedEvent says the answer being prepared or spoken was stopped: by the
	// client's "interrupt", or by the caller asking something new (barge-in).
	interruptedEvent struct {
		Type string `json:"type"` // "interrupted"
	}
	// ErrorEvent reports a failed turn; the session stays open.
	ErrorEvent struct {
		Type  string `json:"type"` // "error"
		Error string `json:"error"`
	}
)

// NewErrorEvent builds the event a Responder emits for a failed turn.
func NewErrorEvent(err error) ErrorEvent { return ErrorEvent{Type: "error", Error: err.Error()} }

const (
	stateListening = "listening"
	stateHearing   = "hearing"
	stateThinking  = "thinking"
	stateSpeaking  = "speaking"

	// maxQueuedTurns is how many questions may wait while one is answered.
	maxQueuedTurns = 4
	// maxMessageBytes caps a data-channel message from the client.
	maxMessageBytes = 16 << 10
	// maxBacklog caps the events kept until the data channel opens.
	maxBacklog = 32
	// echoTail is how long after the last reply frame its echo may still come back on the
	// caller's microphone (network and jitter buffer both ways).
	echoTail = 600 * time.Millisecond
)

// Session is one client's connection. Each has its own peer connection, audio streams,
// utterance detection and answer queue, so clients never see each other's turns.
type Session struct {
	ID   string
	App  string
	User string

	pc      *webrtc.PeerConnection
	out     *webrtc.TrackLocalStaticSample // nil when the client offered no audio
	respond Responder

	ctx    context.Context // cancelled when the session closes
	cancel context.CancelFunc
	turns  chan Turn
	// pending counts turns queued or being answered.
	pending atomic.Int32
	// allowBargeIn lets the caller interrupt: speaking up (or typing) while the assistant is
	// busy stops it and the new question is answered instead. Without it the microphone
	// is ignored while the assistant is busy, and typed questions wait their turn.
	allowBargeIn bool
	// hearing is set while the caller is in the middle of an utterance.
	hearing atomic.Bool
	// lastSpoke is when the last reply frame went out (unix nanoseconds).
	lastSpoke atomic.Int64
	connected atomic.Bool
	failed    atomic.Bool // the connection failed or never came up

	mu         sync.Mutex
	dc         *webrtc.DataChannel
	dcOpen     bool               // events go out at once; before that they wait in backlog
	backlog    [][]byte           // events from before the data channel opened
	turnCancel context.CancelFunc // cancels the turn being answered
	asking     []int16            // the spoken question whose answer is being prepared
	playback   [][]byte           // μ-law frames still to send
	drained    chan struct{}      // closed when playback runs out

	sendMu sync.Mutex // keeps data-channel sends in order

	closeOnce sync.Once
	onClose   func(*Session)    // the manager's bookkeeping
	onEnd     func(failed bool) // Options.OnClose
	createdAt time.Time
}

// Close ends the session and frees its connection. Safe to call more than once.
func (s *Session) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		// Not inline: Close may run inside a peer-connection callback.
		go func() {
			if err := s.pc.Close(); err != nil {
				log.Printf("rtc %s: close: %v", s.ID, err)
			}
		}()
		log.Printf("rtc %s: closed after %s", s.ID, time.Since(s.createdAt).Round(time.Second))
		if s.onClose != nil {
			s.onClose(s)
		}
		if s.onEnd != nil {
			go s.onEnd(s.failed.Load())
		}
	})
}

// SetAnswer applies the client's answer to the offer of a session from Manager.Dial.
func (s *Session) SetAnswer(answer webrtc.SessionDescription) error {
	if answer.Type != webrtc.SDPTypeAnswer || answer.SDP == "" {
		return fmt.Errorf("%w: expected an SDP answer", ErrBadAnswer)
	}
	if err := s.pc.SetRemoteDescription(answer); err != nil {
		return fmt.Errorf("%w: %v", ErrBadAnswer, err)
	}
	return nil
}

// AddICECandidate adds a candidate the client trickled after its offer.
func (s *Session) AddICECandidate(candidate webrtc.ICECandidateInit) error {
	return s.pc.AddICECandidate(candidate)
}

// emit sends an event to the client as JSON. Events from before the data channel opens
// (the greeting starts as soon as the call connects) are kept, up to maxBacklog, and sent
// right after "ready". A session without a data channel just drops them.
func (s *Session) emit(event any) {
	data, err := json.Marshal(event)
	if err != nil {
		log.Printf("rtc %s: encode event: %v", s.ID, err)
		return
	}
	s.mu.Lock()
	if !s.dcOpen {
		if len(s.backlog) < maxBacklog {
			s.backlog = append(s.backlog, data)
		}
		s.mu.Unlock()
		return
	}
	dc := s.dc
	s.mu.Unlock()

	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	s.sendText(dc, data)
}

func (s *Session) sendText(dc *webrtc.DataChannel, data []byte) {
	if err := dc.SendText(string(data)); err != nil {
		log.Printf("rtc %s: send event: %v", s.ID, err)
	}
}

// channelOpened sends "ready", then the events kept while the channel was opening.
func (s *Session) channelOpened(dc *webrtc.DataChannel) {
	ready, _ := json.Marshal(readyEvent{Type: "ready", SessionID: s.ID, User: s.User, App: s.App, Audio: s.out != nil})
	// Hold sendMu across the flush so later events cannot overtake the backlog.
	s.sendMu.Lock()
	s.mu.Lock()
	backlog := s.backlog
	s.backlog, s.dcOpen = nil, true
	s.mu.Unlock()
	s.sendText(dc, ready)
	for _, data := range backlog {
		s.sendText(dc, data)
	}
	s.sendMu.Unlock()
	if s.pending.Load() == 0 {
		s.setState(stateListening)
	}
}

func (s *Session) setState(state string) {
	s.emit(stateEvent{Type: "state", State: state})
}

// enqueue queues a turn, or tells the client it is busy.
func (s *Session) enqueue(turn Turn) {
	s.pending.Add(1)
	select {
	case s.turns <- turn:
	default:
		s.pending.Add(-1)
		s.emit(ErrorEvent{Type: "error", Error: "busy: too many questions waiting"})
	}
}

// work answers the queued turns one at a time until the session closes.
func (s *Session) work() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case turn := <-s.turns:
			s.answer(turn)
			if s.pending.Add(-1) == 0 && !s.hearing.Load() {
				s.setState(stateListening)
			}
		}
	}
}

func (s *Session) answer(turn Turn) {
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	s.mu.Lock()
	s.turnCancel, s.asking = cancel, turn.pcm
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.turnCancel = nil
		s.mu.Unlock()
	}()

	s.setState(stateThinking)
	if s.out != nil {
		turn.Say = func(speech []byte) { s.say(ctx, speech) }
	}
	speech := s.respond(ctx, turn, s.emit)
	s.mu.Lock()
	s.asking = nil // answered (or abandoned): no longer open to the caller going on
	s.mu.Unlock()
	if speech == nil || s.out == nil || ctx.Err() != nil {
		return
	}
	frames, err := speechFrames(speech)
	if err != nil {
		log.Printf("rtc %s: reply audio: %v", s.ID, err)
		s.emit(ErrorEvent{Type: "error", Error: "could not play the spoken reply"})
		return
	}
	s.setState(stateSpeaking)
	s.play(ctx, frames)
}

// interrupt stops the answer being prepared or spoken, and tells the client if there was
// one.
func (s *Session) interrupt() {
	if s.stop() {
		s.emit(interruptedEvent{Type: "interrupted"})
	}
}

// stop cancels the turn being answered and drops unsent reply audio. It reports whether
// there was anything to stop.
func (s *Session) stop() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	stopped := s.turnCancel != nil || len(s.playback) > 0
	if s.turnCancel != nil {
		s.turnCancel()
	}
	s.clearPlayback()
	return stopped
}

// bargeIn makes way for the caller, who has started a new question: the questions still
// waiting are dropped and the answer being prepared or spoken is stopped. It returns the
// spoken question that was still being answered (nil if none): the caller probably paused
// and went on with it, so the new utterance is its continuation.
func (s *Session) bargeIn() (unanswered []int16) {
	dropped := 0
	for drained := false; !drained; {
		select {
		case <-s.turns:
			s.pending.Add(-1)
			dropped++
		default:
			drained = true
		}
	}
	s.mu.Lock()
	unanswered = s.asking
	s.mu.Unlock()
	if s.stop() || dropped > 0 {
		s.emit(interruptedEvent{Type: "interrupted"})
	}
	return unanswered
}

// speakingRecently reports whether reply audio went out within echoTail, so the
// microphone may carry its echo.
func (s *Session) speakingRecently() bool {
	return time.Since(time.Unix(0, s.lastSpoke.Load())) < echoTail
}

// say queues speech for the sender without waiting, unless the turn is over (ctx done).
func (s *Session) say(ctx context.Context, speech []byte) {
	frames, err := speechFrames(speech)
	if err != nil {
		log.Printf("rtc %s: interim audio: %v", s.ID, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() == nil {
		s.playback = append(s.playback, frames...)
	}
}

// play queues frames for the sender, after any said while the answer was prepared, and
// waits until they are sent or ctx ends.
func (s *Session) play(ctx context.Context, frames [][]byte) {
	s.mu.Lock()
	s.playback = append(s.playback, frames...)
	if len(s.playback) == 0 {
		s.mu.Unlock()
		return // nothing to wait for
	}
	if s.drained == nil {
		s.drained = make(chan struct{})
	}
	drained := s.drained
	s.mu.Unlock()

	select {
	case <-drained:
	case <-ctx.Done():
		s.mu.Lock()
		s.clearPlayback()
		s.mu.Unlock()
	}
}

// clearPlayback drops unsent frames. Callers hold s.mu.
func (s *Session) clearPlayback() {
	s.playback = nil
	if s.drained != nil {
		close(s.drained)
		s.drained = nil
	}
}

// nextFrame returns the next reply frame, or silence.
func (s *Session) nextFrame() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.playback) == 0 {
		return silenceFrame
	}
	frame := s.playback[0]
	s.playback = s.playback[1:]
	s.lastSpoke.Store(time.Now().UnixNano())
	if len(s.playback) == 0 {
		s.clearPlayback()
	}
	return frame
}

// send writes one frame every 20 ms. Silence fills the gaps between replies so the
// client's jitter buffer sees a steady stream.
func (s *Session) send() {
	ticker := time.NewTicker(frameDuration)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if !s.connected.Load() {
				continue
			}
			if err := s.out.WriteSample(media.Sample{Data: s.nextFrame(), Duration: frameDuration}); err != nil {
				log.Printf("rtc %s: write audio: %v", s.ID, err)
				return
			}
		}
	}
}

// listen reads the client's microphone and queues each utterance as a turn. When the
// caller starts speaking while the assistant is busy, the assistant stops (barge-in).
func (s *Session) listen(track *webrtc.TrackRemote) {
	if !strings.EqualFold(track.Codec().MimeType, webrtc.MimeTypePCMU) {
		log.Printf("rtc %s: ignoring %s track", s.ID, track.Codec().MimeType)
		return
	}
	seg := newSegmenter()
	var unanswered []int16 // a question interrupted while the caller went on with it
	for {
		packet, _, err := track.ReadRTP()
		if err != nil {
			return // the session closed
		}
		sens := idle
		if s.pending.Load() > 0 && !seg.inUtterance() {
			if !s.allowBargeIn {
				seg.reset()
				continue
			}
			sens = busy
			if s.speakingRecently() {
				sens = overSpeech
			}
		}

		started, utterance := seg.push(decodeMulaw(packet.Payload), sens)
		if started {
			s.hearing.Store(true)
			if sens != idle {
				unanswered = s.bargeIn()
				log.Printf("rtc %s: caller interrupted", s.ID)
			}
			s.setState(stateHearing)
		}
		if !s.hearing.Load() || seg.inUtterance() {
			continue
		}
		// The utterance ended.
		s.hearing.Store(false)
		if unanswered != nil {
			utterance = joinUtterances(unanswered, utterance)
			unanswered = nil
		}
		if utterance != nil {
			s.enqueue(Turn{Audio: encodeWAV(utterance, sampleRate), pcm: utterance})
		} else if s.pending.Load() == 0 {
			s.setState(stateListening) // only a noise
		}
	}
}

// joinUtterances is a question the caller paused in and then went on with, as one
// utterance of at most maxUtterance (the end is kept).
func joinUtterances(first, rest []int16) []int16 {
	joined := append(append(make([]int16, 0, len(first)+len(rest)), first...), rest...)
	if over := len(joined) - maxUtterance; over > 0 {
		joined = joined[over:]
	}
	return joined
}

// onDataChannel takes the client's data channel for events and typed questions.
func (s *Session) onDataChannel(dc *webrtc.DataChannel) {
	s.mu.Lock()
	if s.dc != nil {
		s.mu.Unlock()
		log.Printf("rtc %s: ignoring extra data channel %q", s.ID, dc.Label())
		return
	}
	s.dc = dc
	s.mu.Unlock()

	dc.OnOpen(func() { s.channelOpened(dc) })
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		if len(msg.Data) > maxMessageBytes {
			s.emit(ErrorEvent{Type: "error", Error: "message too large"})
			return
		}
		var m clientMessage
		if err := json.Unmarshal(msg.Data, &m); err != nil {
			s.emit(ErrorEvent{Type: "error", Error: "invalid JSON message"})
			return
		}
		switch m.Type {
		case "text":
			if strings.TrimSpace(m.Text) == "" {
				s.emit(ErrorEvent{Type: "error", Error: "text required"})
				return
			}
			if s.allowBargeIn {
				s.bargeIn() // a new question replaces the one being answered
			}
			s.enqueue(Turn{Text: m.Text, Speak: m.Speak})
		case "interrupt":
			s.interrupt()
		default:
			s.emit(ErrorEvent{Type: "error", Error: "unknown message type " + strconv.Quote(m.Type)})
		}
	})
}
