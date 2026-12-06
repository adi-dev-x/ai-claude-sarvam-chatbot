package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"aichatbot/internal/chat"
)

var testNow = time.Date(2026, 12, 3, 10, 0, 0, 0, ist)

func newTestService(store Store) *Service {
	svc := NewService(store, []Agent{
		{Name: "irrl", Title: "Rental Assistant", Description: "rental figures"},
		{Name: "bamboo", Title: "BambooLoops Assistant", Description: "the platform"},
		{Name: "central", Title: "Front Desk"},
	})
	svc.now = func() time.Time { return testNow }
	return svc
}

func TestBook(t *testing.T) {
	svc := newTestService(NewMemory())
	ctx := context.Background()
	a, err := svc.Book(ctx, Booking{Agent: "irrl", UserID: 7, UserName: " Alice ", At: testNow.Add(time.Minute), Reason: " overdue returns ", BookedBy: "central"})
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == 0 || a.Status != StatusScheduled || a.UserName != "Alice" || a.Reason != "overdue returns" || a.BookedBy != "central" {
		t.Fatalf("booked %+v", a)
	}
	// A time a moment ago means now.
	if a, err := svc.Book(ctx, Booking{Agent: "irrl", UserID: 7, At: testNow.Add(-time.Minute)}); err != nil || !a.ScheduledAt.Equal(testNow) {
		t.Fatalf("just past: %v %v", a, err)
	}
	for name, b := range map[string]Booking{
		"unknown agent": {Agent: "nope", UserID: 7, At: testNow},
		"no user":       {Agent: "irrl", At: testNow},
		"no time":       {Agent: "irrl", UserID: 7},
		"past":          {Agent: "irrl", UserID: 7, At: testNow.Add(-time.Hour)},
		"too far":       {Agent: "irrl", UserID: 7, At: testNow.Add(100 * 24 * time.Hour)},
	} {
		if _, err := svc.Book(ctx, b); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestGreeting(t *testing.T) {
	a := Appointment{UserName: "Alice", Reason: "your overdue returns."}
	if got := Greeting(a, "Rental Assistant"); got != "Hello Alice, this is Rental Assistant. You asked us to call you about your overdue returns. How can I help?" {
		t.Errorf("greeting %q", got)
	}
	if got := Greeting(Appointment{}, "Rental Assistant"); got != "Hello, this is Rental Assistant, calling as you asked. How can I help?" {
		t.Errorf("greeting %q", got)
	}
}

// fakeDialer answers each attempt with the next outcome.
type fakeDialer struct {
	mu       sync.Mutex
	outcomes []string
	dialed   []Appointment
}

func (f *fakeDialer) Dial(ctx context.Context, a Appointment, answered func(string)) DialResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dialed = append(f.dialed, a)
	outcome := f.outcomes[0]
	f.outcomes = f.outcomes[1:]
	if outcome == OutcomeAnswered {
		answered("call-1")
	}
	return DialResult{Outcome: outcome, CallID: "call-1", Detail: outcome}
}

// runOnce books one call and runs the scheduler at times until it is settled.
func runOnce(t *testing.T, dialers map[string]Dialer, attempts int) *Appointment {
	t.Helper()
	store := NewMemory()
	svc := newTestService(store)
	a, err := svc.Book(context.Background(), Booking{Agent: "irrl", UserID: 7, At: testNow.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	s := NewScheduler(store, dialers, SchedulerConfig{MaxAttempts: attempts, RetryDelay: time.Minute})
	now := testNow
	for i := 0; i < 10; i++ {
		s.now = func() time.Time { return now }
		s.Tick(context.Background())
		s.Wait()
		now = now.Add(time.Minute)
	}
	got, _ := store.Get(context.Background(), a.ID)
	return got
}

func TestSchedulerAnswered(t *testing.T) {
	d := &fakeDialer{outcomes: []string{OutcomeAnswered}}
	a := runOnce(t, map[string]Dialer{"irrl": d}, 3)
	if a.Status != StatusCompleted || a.Attempts != 1 || a.AnsweredAt == nil || a.CallID != "call-1" || a.EndedAt == nil {
		t.Fatalf("appointment %+v", a)
	}
	// Not before its time: the first tick (at testNow) placed nothing.
	if len(d.dialed) != 1 {
		t.Fatalf("dialed %d times", len(d.dialed))
	}
}

func TestSchedulerRetriesThenMissed(t *testing.T) {
	d := &fakeDialer{outcomes: []string{OutcomeUnreachable, OutcomeNoAnswer, OutcomeNoAnswer}}
	a := runOnce(t, map[string]Dialer{"irrl": d}, 3)
	if a.Status != StatusMissed || a.Attempts != 3 || a.LastError != OutcomeNoAnswer {
		t.Fatalf("appointment %+v", a)
	}
}

func TestSchedulerRetryThenAnswered(t *testing.T) {
	d := &fakeDialer{outcomes: []string{OutcomeNoAnswer, OutcomeAnswered}}
	if a := runOnce(t, map[string]Dialer{"irrl": d}, 3); a.Status != StatusCompleted || a.Attempts != 2 {
		t.Fatalf("appointment %+v", a)
	}
}

func TestSchedulerDeclined(t *testing.T) {
	d := &fakeDialer{outcomes: []string{OutcomeDeclined}}
	if a := runOnce(t, map[string]Dialer{"irrl": d}, 3); a.Status != StatusDeclined || a.Attempts != 1 {
		t.Fatalf("appointment %+v", a)
	}
}

func TestSchedulerNoDialer(t *testing.T) {
	if a := runOnce(t, map[string]Dialer{}, 3); a.Status != StatusFailed || !strings.Contains(a.LastError, "no WebCall account") {
		t.Fatalf("appointment %+v", a)
	}
}

func TestRecover(t *testing.T) {
	store := NewMemory()
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		_ = store.Create(ctx, &Appointment{Agent: "irrl", UserID: 7, ScheduledAt: testNow})
	}
	_, _ = store.ClaimDue(ctx, testNow, 10)
	_ = store.Answered(ctx, 1, "c", testNow)
	if n, err := store.Recover(ctx); n != 2 || err != nil {
		t.Fatalf("recovered %d, %v", n, err)
	}
	answered, _ := store.Get(ctx, 1)
	unanswered, _ := store.Get(ctx, 2)
	if answered.Status != StatusCompleted || unanswered.Status != StatusScheduled {
		t.Fatalf("after recover: %s, %s", answered.Status, unanswered.Status)
	}
}

// runTool runs one of central's tools as caller.
func runTool(t *testing.T, svc *Service, name string, caller *chat.Caller, input string) (map[string]any, error) {
	t.Helper()
	ctx := context.Background()
	if caller != nil {
		ctx = chat.WithCaller(ctx, caller)
	}
	out, err := svc.Tools("central")[name].Run(ctx, json.RawMessage(input))
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("%s: %s", name, out)
	}
	return m, nil
}

func TestTools(t *testing.T) {
	store := NewMemory()
	svc := newTestService(store)
	alice := &chat.Caller{WebCallID: 7, Name: "Alice"}

	tools := svc.Tools("central")
	if !strings.Contains(string(tools[ToolScheduleCall].InputSchema), `"enum":["bamboo","irrl"]`) {
		t.Fatalf("schedule_call schema: %s", tools[ToolScheduleCall].InputSchema)
	}
	agents, _ := runTool(t, svc, ToolListAgents, nil, `{}`)
	if list := agents["agents"].([]any); len(list) != 2 {
		t.Fatalf("agents (central left out): %v", list)
	}

	booked, err := runTool(t, svc, ToolScheduleCall, alice, `{"agent":"irrl","minutes_from_now":1,"reason":"overdue returns"}`)
	if err != nil {
		t.Fatal(err)
	}
	b := booked["booked"].(map[string]any)
	if b["when"] != "Thursday 3 December, 10:01 IST" || b["agent_title"] != "Rental Assistant" {
		t.Fatalf("booked %v", b)
	}
	saved, _ := store.Get(context.Background(), 1)
	if saved.UserID != 7 || saved.UserName != "Alice" || saved.BookedBy != "central" || saved.Reason != "overdue returns" {
		t.Fatalf("saved %+v", saved)
	}
	if _, err := runTool(t, svc, ToolScheduleCall, alice, `{"agent":"bamboo","time":"2026-12-03 16:30","reason":""}`); err != nil {
		t.Fatal(err)
	}
	if at, _ := store.Get(context.Background(), 2); !at.ScheduledAt.Equal(time.Date(2026, 12, 3, 16, 30, 0, 0, ist)) {
		t.Fatalf("clock time booked for %s", at.ScheduledAt)
	}

	for _, input := range []string{
		`{"agent":"irrl","reason":"x"}`, // no time
		`{"agent":"irrl","minutes_from_now":1,"time":"2026-12-03 16:30","reason":"x"}`, // both
		`{"agent":"irrl","time":"4pm","reason":"x"}`,                                   // bad format
	} {
		if _, err := runTool(t, svc, ToolScheduleCall, alice, input); err == nil {
			t.Errorf("%s: booked", input)
		}
	}
	// Only someone on a WebCall call can book, list or cancel.
	for _, name := range []string{ToolScheduleCall, ToolListCalls, ToolCancelCall} {
		if _, err := runTool(t, svc, name, nil, `{"agent":"irrl","minutes_from_now":1,"reason":"","id":1}`); !errors.Is(err, errNoCaller) {
			t.Errorf("%s without a caller: %v", name, err)
		}
	}

	list, _ := runTool(t, svc, ToolListCalls, alice, `{}`)
	if calls := list["calls"].([]any); len(calls) != 2 {
		t.Fatalf("calls %v", calls)
	}
	bob := &chat.Caller{WebCallID: 8, Name: "Bob"}
	if _, err := runTool(t, svc, ToolCancelCall, bob, `{"id":1}`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Bob cancelled Alice's call: %v", err)
	}
	if _, err := runTool(t, svc, ToolCancelCall, alice, `{"id":1}`); err != nil {
		t.Fatal(err)
	}
	if _, err := runTool(t, svc, ToolCancelCall, alice, `{"id":1}`); !errors.Is(err, ErrNotCancellable) {
		t.Fatalf("cancelled twice: %v", err)
	}
}

// No app has a WebCall account: the schemas must still be valid JSON with no empty enum.
func TestToolsNoAgents(t *testing.T) {
	svc := NewService(NewMemory(), nil)
	for name, tool := range svc.Tools("central") {
		var schema map[string]any
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatalf("%s schema: %v: %s", name, err, tool.InputSchema)
		}
		if strings.Contains(string(tool.InputSchema), `"enum":null`) || strings.Contains(string(tool.InputSchema), `"enum":[]`) {
			t.Fatalf("%s schema has an empty enum: %s", name, tool.InputSchema)
		}
	}
}
