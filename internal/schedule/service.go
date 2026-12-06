package schedule

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	// maxAhead is how far ahead a call can be booked.
	maxAhead = 90 * 24 * time.Hour
	// maxReason caps the reason's length.
	maxReason = 500
)

// Agent is an agent that can place booked calls.
type Agent struct {
	// Name is the app name, e.g. "irrl".
	Name string `json:"name"`
	// Title is what users see, e.g. "Rental Assistant".
	Title string `json:"title"`
	// Description says what it handles.
	Description string `json:"description,omitempty"`
}

// Service books, lists and cancels appointments.
type Service struct {
	store  Store
	agents map[string]Agent
	now    func() time.Time
}

// NewService books calls with agents, kept in store.
func NewService(store Store, agents []Agent) *Service {
	byName := make(map[string]Agent, len(agents))
	for _, a := range agents {
		byName[a.Name] = a
	}
	return &Service{store: store, agents: byName, now: time.Now}
}

// Store is where the appointments are kept.
func (s *Service) Store() Store { return s.store }

// Agents are the agents calls can be booked with, by name.
func (s *Service) Agents() []Agent {
	out := make([]Agent, 0, len(s.agents))
	for _, a := range s.agents {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Agent returns the agent named name.
func (s *Service) Agent(name string) (Agent, bool) {
	a, ok := s.agents[name]
	return a, ok
}

// Booking asks for a call.
type Booking struct {
	Agent    string
	UserID   int64
	UserName string
	// At is when to call; a time just past means now.
	At       time.Time
	Reason   string
	BookedBy string
}

// Book saves a booking as a scheduled appointment. Errors wrapping ErrInvalid are the
// caller's to fix.
func (s *Service) Book(ctx context.Context, b Booking) (*Appointment, error) {
	if _, ok := s.agents[b.Agent]; !ok {
		names := make([]string, 0, len(s.agents))
		for _, a := range s.Agents() {
			names = append(names, a.Name)
		}
		return nil, fmt.Errorf("%w: no agent %q can place calls (agents: %s)", ErrInvalid, b.Agent, strings.Join(names, ", "))
	}
	if b.UserID <= 0 {
		return nil, fmt.Errorf("%w: the WebCall user to call is required", ErrInvalid)
	}
	now := s.now()
	switch {
	case b.At.IsZero():
		return nil, fmt.Errorf("%w: the time of the call is required", ErrInvalid)
	case b.At.Before(now.Add(-5 * time.Minute)):
		return nil, fmt.Errorf("%w: %s has already passed (it is now %s)", ErrInvalid, localTime(b.At), localTime(now))
	case b.At.After(now.Add(maxAhead)):
		return nil, fmt.Errorf("%w: calls can be booked up to 90 days ahead", ErrInvalid)
	case b.At.Before(now):
		b.At = now
	}
	reason := strings.TrimSpace(b.Reason)
	if r := []rune(reason); len(r) > maxReason {
		reason = string(r[:maxReason])
	}
	a := &Appointment{
		Agent: b.Agent, UserID: b.UserID, UserName: strings.TrimSpace(b.UserName), Reason: reason,
		ScheduledAt: b.At, BookedBy: b.BookedBy,
	}
	if err := s.store.Create(ctx, a); err != nil {
		return nil, fmt.Errorf("save appointment: %w", err)
	}
	return a, nil
}

// Greeting is what the agent titled agentTitle says when the user answers a's call.
func Greeting(a Appointment, agentTitle string) string {
	hello := "Hello"
	if a.UserName != "" {
		hello += " " + a.UserName
	}
	if a.Reason == "" {
		return fmt.Sprintf("%s, this is %s, calling as you asked. How can I help?", hello, agentTitle)
	}
	return fmt.Sprintf("%s, this is %s. You asked us to call you about %s. How can I help?",
		hello, agentTitle, strings.TrimSuffix(a.Reason, "."))
}
