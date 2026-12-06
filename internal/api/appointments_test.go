package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aichatbot/internal/appconfig"
	"aichatbot/internal/chat"
	"aichatbot/internal/rtc"
	"aichatbot/internal/schedule"
)

func appointmentRoutes(t *testing.T) (http.Handler, *schedule.Memory) {
	t.Helper()
	store := schedule.NewMemory()
	h := NewHandler(&fakeSpeech{}, map[string]*App{})
	h.EnableAppointments(schedule.NewService(store, []schedule.Agent{{Name: "irrl", Title: "Rental Assistant"}}))
	return h.Routes("/ai", "*"), store
}

func do(t *testing.T, routes http.Handler, method, path string) int {
	t.Helper()
	w := httptest.NewRecorder()
	routes.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w.Code
}

func TestAppointmentRoutes(t *testing.T) {
	routes, store := appointmentRoutes(t)

	code, out := post(t, routes, "/ai/appointments", "application/json",
		[]byte(`{"agent": "irrl", "user_id": 7, "user_name": "Alice", "minutes_from_now": 1, "reason": "returns"}`))
	if code != http.StatusCreated || out["status"] != "scheduled" || out["booked_by"] != "api" || out["id"] != float64(1) {
		t.Fatalf("book: %d %v", code, out)
	}
	if code, _ := post(t, routes, "/ai/appointments", "application/json",
		[]byte(`{"agent": "irrl", "user_id": 8, "at": "2026-12-31T10:00:00+05:30"}`)); code != http.StatusCreated {
		t.Fatalf("book at a time: %d", code)
	}
	for _, body := range []string{
		`nope`,
		`{"agent": "nope", "user_id": 7, "minutes_from_now": 1}`,
		`{"agent": "irrl", "minutes_from_now": 1}`,
		`{"agent": "irrl", "user_id": 7, "at": "tomorrow"}`,
		`{"agent": "irrl", "user_id": 7, "minutes_from_now": -1}`,
		`{"agent": "irrl", "user_id": 7, "minutes_from_now": 1, "at": "2026-12-31T10:00:00Z"}`,
	} {
		if code, out := post(t, routes, "/ai/appointments", "application/json", []byte(body)); code != http.StatusBadRequest {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}

	w := httptest.NewRecorder()
	routes.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ai/appointments?user_id=7&status=scheduled", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"user_name":"Alice"`) || strings.Contains(w.Body.String(), `"user_id":8`) {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	for path, want := range map[string]int{
		"/ai/appointments?user_id=x": http.StatusBadRequest,
		"/ai/appointments?limit=0":   http.StatusBadRequest,
		"/ai/appointments/1":         http.StatusOK,
		"/ai/appointments/99":        http.StatusNotFound,
		"/ai/appointments/x":         http.StatusBadRequest,
	} {
		if code := do(t, routes, http.MethodGet, path); code != want {
			t.Errorf("GET %s: %d, want %d", path, code, want)
		}
	}

	if code := do(t, routes, http.MethodDelete, "/ai/appointments/1"); code != http.StatusOK {
		t.Fatalf("cancel: %d", code)
	}
	if code := do(t, routes, http.MethodDelete, "/ai/appointments/1"); code != http.StatusConflict {
		t.Fatalf("cancel twice: %d", code)
	}
	if a, _ := store.Get(context.Background(), 1); a.Status != schedule.StatusCancelled {
		t.Fatalf("status %s", a.Status)
	}
}

func TestAppointmentRoutesOff(t *testing.T) {
	routes := NewHandler(&fakeSpeech{}, map[string]*App{}).Routes("/ai", "*")
	if code := do(t, routes, http.MethodGet, "/ai/appointments"); code != http.StatusNotFound {
		t.Fatalf("appointments without a database: %d", code)
	}
}

// callerAssistant records each request's caller and history.
type callerAssistant struct {
	requests []chat.Request
}

func (a *callerAssistant) Run(ctx context.Context, req chat.Request) (*chat.Result, error) {
	a.requests = append(a.requests, req)
	return &chat.Result{Answer: "ok"}, nil
}

// A scheduled call: the assistant knows who it is talking to and why it called.
func TestNewCallResponder(t *testing.T) {
	assistant := &callerAssistant{}
	h := NewHandler(&fakeSpeech{language: "en-IN"}, map[string]*App{"irrl": {Assistant: assistant, Greeting: "App greeting"}})
	alice := &chat.Caller{WebCallID: 7, Name: "Alice"}
	why := []chat.Exchange{{Question: "Please call me back about returns.", Answer: "Hello Alice, ..."}}
	respond, err := h.NewCallResponder("irrl", CallOptions{Greeting: "Hello Alice, ...", Caller: alice, History: why})
	if err != nil {
		t.Fatal(err)
	}
	var events collect
	respond(context.Background(), rtc.Turn{Opening: true}, events.emit)
	respond(context.Background(), rtc.Turn{Text: "which ones?"}, events.emit)
	respond(context.Background(), rtc.Turn{Text: "thanks"}, events.emit)

	if g := events[0].(rtcGreeting); g.Text != "Hello Alice, ..." {
		t.Fatalf("greeting %q (not the app's: this call has its own)", g.Text)
	}
	first := assistant.requests[0]
	if first.Caller != alice || len(first.History) != 1 || first.History[0] != why[0] {
		t.Fatalf("first request %+v", first)
	}
	if second := assistant.requests[1]; len(second.History) != 2 {
		t.Fatalf("second request history %v", second.History)
	}
	why[0].Question = "changed" // the responder keeps its own copy
	if assistant.requests[1].History[0].Question == "changed" {
		t.Fatal("history shared with the caller's slice")
	}

	if _, err := h.NewCallResponder("irrl", CallOptions{Mode: appconfig.ModeRAG}); err == nil {
		t.Fatal("rag mode without a RAG service")
	}
	if _, err := h.NewCallResponder("irrl", CallOptions{Mode: "video"}); err == nil {
		t.Fatal("unknown mode")
	}
}
