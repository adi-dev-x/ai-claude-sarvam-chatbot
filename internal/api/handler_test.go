package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aichatbot/internal/appconfig"
	"aichatbot/internal/backend"
	"aichatbot/internal/rag"
)

// TestRoutes checks that the {app} segment picks the app and that an app only answers the
// endpoints it is configured for. These requests fail before any Sarvam or Claude call.
func TestRoutes(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data": []}`))
	}))
	defer healthy.Close()

	h := NewHandler(nil, map[string]*App{
		"bamboo": {RAG: rag.NewClient("http://unused", "/q")},
		"irrl":   {Backend: backend.NewClient("irrl", appconfig.Backend{BaseURL: healthy.URL, PathPrefix: "/", HealthEndpoint: "ping"})},
		"other":  {Backend: backend.NewClient("other", appconfig.Backend{BaseURL: "http://unused"})},
	})
	routes := h.Routes("/irrl/ai", "*")

	tests := []struct {
		method, path string
		status       int
		body         string
	}{
		{"POST", "/irrl/ai/nope/transcribetask", http.StatusNotFound, `unknown app \"nope\"`},
		{"POST", "/irrl/ai/nope/transcriberag", http.StatusNotFound, `unknown app \"nope\"`},
		{"POST", "/irrl/ai/bamboo/transcribetask", http.StatusNotFound, `app \"bamboo\" has no task backend`},
		{"POST", "/irrl/ai/irrl/transcriberag", http.StatusNotFound, `app \"irrl\" has no RAG service`},
		{"GET", "/irrl/ai/irrl/transcribetask", http.StatusMethodNotAllowed, ""},
		{"POST", "/irrl/ai/irrl/transcribe", http.StatusNotFound, ""},
		{"GET", "/irrl/ai/health", http.StatusOK, `"apps":{"irrl":"ok","other":"not checked"}`},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			routes.ServeHTTP(w, httptest.NewRequest(tt.method, tt.path, strings.NewReader(`{"text": "hi"}`)))
			if w.Code != tt.status || !strings.Contains(w.Body.String(), tt.body) {
				t.Errorf("got %d %s, want %d containing %s", w.Code, w.Body, tt.status, tt.body)
			}
		})
	}
}

func TestHealthUnavailable(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer down.Close()

	h := NewHandler(nil, map[string]*App{
		"irrl": {Backend: backend.NewClient("irrl", appconfig.Backend{BaseURL: down.URL, PathPrefix: "/", HealthEndpoint: "ping"})},
	})
	w := httptest.NewRecorder()
	h.Routes("", "*").ServeHTTP(w, httptest.NewRequest("GET", "/health", nil))

	var body struct {
		Status string            `json:"status"`
		Apps   map[string]string `json:"apps"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusServiceUnavailable || body.Status != "unavailable" || !strings.Contains(body.Apps["irrl"], "401") {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
}
