package schedule

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"
)

// Memory is a Store in memory, for tests.
type Memory struct {
	mu     sync.Mutex
	nextID int64
	rows   map[int64]*Appointment
}

func NewMemory() *Memory { return &Memory{rows: make(map[int64]*Appointment)} }

func (m *Memory) Create(ctx context.Context, a *Appointment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	a.ID, a.Status, a.CreatedAt = m.nextID, StatusScheduled, time.Now()
	saved := *a
	m.rows[a.ID] = &saved
	return nil
}

func (m *Memory) Get(ctx context.Context, id int64) (*Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.rows[id]
	if !ok {
		return nil, ErrNotFound
	}
	copied := *a
	return &copied, nil
}

func (m *Memory) List(ctx context.Context, f Filter) ([]Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f.Limit <= 0 {
		f.Limit = 50
	}
	out := []Appointment{}
	for _, a := range m.rows {
		if (f.UserID == 0 || a.UserID == f.UserID) && (len(f.Statuses) == 0 || slices.Contains(f.Statuses, a.Status)) {
			out = append(out, *a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ScheduledAt.Equal(out[j].ScheduledAt) {
			return out[i].ScheduledAt.After(out[j].ScheduledAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (m *Memory) Cancel(ctx context.Context, id, userID int64) (*Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.rows[id]
	if !ok || (userID != 0 && a.UserID != userID) {
		return nil, ErrNotFound
	}
	if a.Status != StatusScheduled {
		return nil, fmt.Errorf("%w (it is %s)", ErrNotCancellable, a.Status)
	}
	now := time.Now()
	a.Status, a.EndedAt = StatusCancelled, &now
	copied := *a
	return &copied, nil
}

func (m *Memory) ClaimDue(ctx context.Context, now time.Time, limit int) ([]Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var due []*Appointment
	for _, a := range m.rows {
		if a.Status == StatusScheduled && !a.ScheduledAt.After(now) {
			due = append(due, a)
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].ScheduledAt.Before(due[j].ScheduledAt) })
	out := []Appointment{}
	for _, a := range due {
		if len(out) == limit {
			break
		}
		a.Status, a.CallID = StatusCalling, ""
		a.Attempts++
		out = append(out, *a)
	}
	return out, nil
}

// calling runs f on the appointment if it is calling.
func (m *Memory) calling(id int64, f func(a *Appointment)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.rows[id]; ok && a.Status == StatusCalling {
		f(a)
	}
	return nil
}

func (m *Memory) Answered(ctx context.Context, id int64, callID string, at time.Time) error {
	return m.calling(id, func(a *Appointment) { a.AnsweredAt, a.CallID = &at, callID })
}

func (m *Memory) Retry(ctx context.Context, id int64, at time.Time, callID, lastError string) error {
	return m.calling(id, func(a *Appointment) {
		a.Status, a.ScheduledAt, a.CallID, a.LastError = StatusScheduled, at, callID, lastError
	})
}

func (m *Memory) Finish(ctx context.Context, id int64, status, callID, lastError string, at time.Time) error {
	return m.calling(id, func(a *Appointment) {
		a.Status, a.CallID, a.LastError, a.EndedAt = status, callID, lastError, &at
	})
}

func (m *Memory) Recover(ctx context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, a := range m.rows {
		if a.Status != StatusCalling {
			continue
		}
		n++
		if a.AnsweredAt != nil {
			now := time.Now()
			a.Status, a.EndedAt = StatusCompleted, &now
		} else {
			a.Status, a.LastError = StatusScheduled, "the server restarted during the call"
		}
	}
	return n, nil
}
