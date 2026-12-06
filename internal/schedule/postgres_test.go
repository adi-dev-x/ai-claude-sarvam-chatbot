package schedule

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// TestPostgres runs the store against TEST_DATABASE_URL, a database it may write to.
func TestPostgres(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	store, err := OpenPostgres(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.pool.Exec(ctx, `TRUNCATE appointments RESTART IDENTITY`); err != nil {
		t.Fatal(err)
	}
	// The schema can be applied again.
	if _, err := OpenPostgres(ctx, url); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Truncate(time.Millisecond)
	a := &Appointment{Agent: "irrl", UserID: 7, UserName: "Alice", Reason: "returns", ScheduledAt: now.Add(time.Minute), BookedBy: "central"}
	if err := store.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	if a.ID == 0 || a.Status != StatusScheduled || a.CreatedAt.IsZero() {
		t.Fatalf("created %+v", a)
	}
	b := &Appointment{Agent: "bamboo", UserID: 8, ScheduledAt: now.Add(-time.Minute)}
	_ = store.Create(ctx, b)

	due, err := store.ClaimDue(ctx, now, 10)
	if err != nil || len(due) != 1 || due[0].ID != b.ID || due[0].Status != StatusCalling || due[0].Attempts != 1 {
		t.Fatalf("due %+v %v", due, err)
	}
	if again, _ := store.ClaimDue(ctx, now, 10); len(again) != 0 {
		t.Fatal("claimed twice")
	}
	_ = store.Retry(ctx, b.ID, now, "c1", "no-answer")
	due, _ = store.ClaimDue(ctx, now, 10)
	if len(due) != 1 || due[0].Attempts != 2 || due[0].LastError != "no-answer" {
		t.Fatalf("after retry %+v", due)
	}
	_ = store.Answered(ctx, b.ID, "c2", now)
	_ = store.Finish(ctx, b.ID, StatusCompleted, "c2", "", now)
	got, _ := store.Get(ctx, b.ID)
	if got.Status != StatusCompleted || got.CallID != "c2" || got.AnsweredAt == nil || got.EndedAt == nil {
		t.Fatalf("finished %+v", got)
	}

	list, err := store.List(ctx, Filter{UserID: 7, Statuses: []string{StatusScheduled}})
	if err != nil || len(list) != 1 || list[0].ID != a.ID || list[0].Reason != "returns" {
		t.Fatalf("list %+v %v", list, err)
	}
	if all, _ := store.List(ctx, Filter{}); len(all) != 2 {
		t.Fatalf("list all: %d", len(all))
	}
	if _, err := store.Cancel(ctx, a.ID, 8); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancel as another user: %v", err)
	}
	if c, err := store.Cancel(ctx, a.ID, 7); err != nil || c.Status != StatusCancelled {
		t.Fatalf("cancel: %+v %v", c, err)
	}
	if _, err := store.Cancel(ctx, b.ID, 0); !errors.Is(err, ErrNotCancellable) {
		t.Fatalf("cancel a completed call: %v", err)
	}
	if _, err := store.Get(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}

	// A call left calling by a crash is scheduled again.
	c := &Appointment{Agent: "irrl", UserID: 9, ScheduledAt: now.Add(-time.Minute)}
	_ = store.Create(ctx, c)
	_, _ = store.ClaimDue(ctx, now, 10)
	if n, err := store.Recover(ctx); n != 1 || err != nil {
		t.Fatalf("recover %d %v", n, err)
	}
	if got, _ := store.Get(ctx, c.ID); got.Status != StatusScheduled {
		t.Fatalf("recovered %+v", got)
	}
}
