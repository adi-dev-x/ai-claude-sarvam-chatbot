package schedule

import (
	"context"
	"log"
	"sync"
	"time"
)

// Outcomes of one attempt to call.
const (
	OutcomeAnswered    = "answered"    // the user picked up; the call is over
	OutcomeNoAnswer    = "no-answer"   // it rang out
	OutcomeDeclined    = "declined"    // the user turned it down
	OutcomeUnreachable = "unreachable" // offline, busy, or the agent is not connected
	OutcomeFailed      = "failed"      // anything else went wrong
)

// DialResult is how one attempt went.
type DialResult struct {
	Outcome string
	// CallID is the WebCall call, when one was started.
	CallID string
	// Detail says why, for the appointment's last_error.
	Detail string
}

// Dialer places one agent's calls.
type Dialer interface {
	// Dial calls a's user and returns when the call is over. answered is called when the
	// user picks up.
	Dial(ctx context.Context, a Appointment, answered func(callID string)) DialResult
}

// DialerFunc adapts a function to Dialer.
type DialerFunc func(ctx context.Context, a Appointment, answered func(callID string)) DialResult

func (f DialerFunc) Dial(ctx context.Context, a Appointment, answered func(callID string)) DialResult {
	return f(ctx, a, answered)
}

// SchedulerConfig tunes the scheduler.
type SchedulerConfig struct {
	// MaxAttempts is how many times a call is tried before it counts as missed (default 3).
	MaxAttempts int
	// RetryDelay is the wait before the next attempt (default 2 minutes).
	RetryDelay time.Duration
	// PollInterval is how often due appointments are looked for (default 5 seconds).
	PollInterval time.Duration
}

// Scheduler places appointments when they are due, each with its agent's Dialer.
type Scheduler struct {
	store   Store
	dialers map[string]Dialer
	cfg     SchedulerConfig
	now     func() time.Time
	wg      sync.WaitGroup
}

// NewScheduler places the appointments in store with the dialers, by agent name.
func NewScheduler(store Store, dialers map[string]Dialer, cfg SchedulerConfig) *Scheduler {
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 3
	}
	if cfg.RetryDelay <= 0 {
		cfg.RetryDelay = 2 * time.Minute
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 5 * time.Second
	}
	return &Scheduler{store: store, dialers: dialers, cfg: cfg, now: time.Now}
}

// Run places due appointments until ctx ends, then waits for the calls in progress. It
// first settles appointments a previous run left calling. Run one scheduler per database:
// a WebCall account can only be signed in once anyway.
func (s *Scheduler) Run(ctx context.Context) {
	if n, err := s.store.Recover(ctx); err != nil {
		log.Printf("schedule: recover: %v", err)
	} else if n > 0 {
		log.Printf("schedule: settled %d appointments left calling by the last run", n)
	}
	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			s.wg.Wait()
			return
		case <-ticker.C:
		}
	}
}

// Tick starts the calls that are due.
func (s *Scheduler) Tick(ctx context.Context) {
	due, err := s.store.ClaimDue(ctx, s.now(), 20)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("schedule: claim due appointments: %v", err)
		}
		return
	}
	for _, a := range due {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.place(ctx, a)
		}()
	}
}

// Wait waits for the calls Tick started.
func (s *Scheduler) Wait() { s.wg.Wait() }

// place makes one attempt at a and records how it went.
func (s *Scheduler) place(ctx context.Context, a Appointment) {
	// The bookkeeping must happen even when ctx ends mid-call.
	bg := context.WithoutCancel(ctx)
	dialer := s.dialers[a.Agent]
	if dialer == nil {
		s.finish(bg, a, StatusFailed, "", "agent "+a.Agent+" has no WebCall account")
		return
	}
	log.Printf("schedule: appointment %d: %s calling user %d (attempt %d)", a.ID, a.Agent, a.UserID, a.Attempts)
	r := dialer.Dial(ctx, a, func(callID string) {
		if err := s.store.Answered(bg, a.ID, callID, s.now()); err != nil {
			log.Printf("schedule: appointment %d: %v", a.ID, err)
		}
	})
	log.Printf("schedule: appointment %d: %s %s", a.ID, r.Outcome, r.Detail)

	var status string
	switch r.Outcome {
	case OutcomeAnswered:
		s.finish(bg, a, StatusCompleted, r.CallID, "")
		return
	case OutcomeDeclined:
		s.finish(bg, a, StatusDeclined, r.CallID, r.Detail)
		return
	case OutcomeNoAnswer:
		status = StatusMissed
	default:
		status = StatusFailed
	}
	if a.Attempts < s.cfg.MaxAttempts && ctx.Err() == nil {
		if err := s.store.Retry(bg, a.ID, s.now().Add(s.cfg.RetryDelay), r.CallID, r.Detail); err != nil {
			log.Printf("schedule: appointment %d: retry: %v", a.ID, err)
		}
		return
	}
	if ctx.Err() != nil { // shutting down: Recover tries again on the next start
		return
	}
	s.finish(bg, a, status, r.CallID, r.Detail)
}

func (s *Scheduler) finish(ctx context.Context, a Appointment, status, callID, detail string) {
	if err := s.store.Finish(ctx, a.ID, status, callID, detail, s.now()); err != nil {
		log.Printf("schedule: appointment %d: finish: %v", a.ID, err)
	}
}
