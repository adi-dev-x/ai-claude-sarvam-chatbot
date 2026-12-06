// Package schedule books calls from an agent to a user, like appointments, and places
// them when they are due. The central agent books them with its tools (see Tools), or
// clients through the API. At the booked time the scheduler has the agent's WebCall
// account call the user, retrying a few times if nobody answers.
package schedule

import (
	"errors"
	"time"
)

// Appointment statuses.
const (
	StatusScheduled = "scheduled" // waiting for its time
	StatusCalling   = "calling"   // the agent is calling, or on the call
	StatusCompleted = "completed" // the user answered
	StatusMissed    = "missed"    // nobody answered, every attempt
	StatusDeclined  = "declined"  // the user turned the call down
	StatusFailed    = "failed"    // the call could not be placed (user offline, busy, no account)
	StatusCancelled = "cancelled"
)

// Appointment is one booked call.
type Appointment struct {
	ID int64 `json:"id"`
	// Agent is the app whose assistant calls, e.g. "irrl".
	Agent string `json:"agent"`
	// UserID is the WebCall user to call; UserName their name when it was booked.
	UserID   int64  `json:"user_id"`
	UserName string `json:"user_name"`
	// Reason is what the user wants to talk about, in English; the call opens with it.
	Reason      string    `json:"reason"`
	ScheduledAt time.Time `json:"scheduled_at"`
	Status      string    `json:"status"`
	Attempts    int       `json:"attempts"`
	LastError   string    `json:"last_error,omitempty"`
	// CallID is the WebCall call of the latest attempt.
	CallID string `json:"call_id,omitempty"`
	// BookedBy is the agent that booked it (e.g. "central"), or "api".
	BookedBy   string     `json:"booked_by"`
	CreatedAt  time.Time  `json:"created_at"`
	AnsweredAt *time.Time `json:"answered_at,omitempty"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
}

// Filter selects appointments for List. Zero fields match everything.
type Filter struct {
	UserID   int64
	Statuses []string
	// Limit caps the rows (default 50).
	Limit int
}

var (
	// ErrNotFound: no such appointment (or not the user's).
	ErrNotFound = errors.New("appointment not found")
	// ErrNotCancellable: the appointment is no longer waiting for its time.
	ErrNotCancellable = errors.New("only a scheduled appointment can be cancelled")
	// ErrInvalid wraps a booking that cannot be made as asked.
	ErrInvalid = errors.New("invalid booking")
)

// ist is the time zone bookings are made and read back in, as in package chat.
var ist = time.FixedZone("IST", 5*60*60+30*60)

// localTime is t as people say it, e.g. "Thursday 3 December, 15:04 IST".
func localTime(t time.Time) string {
	return t.In(ist).Format("Monday 2 January, 15:04 MST")
}
