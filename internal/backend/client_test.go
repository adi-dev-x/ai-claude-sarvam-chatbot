package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aichatbot/internal/appconfig"
)

func TestCall(t *testing.T) {
	var got *http.Request
	var gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got, gotBody = r, string(body)
		if r.URL.Path == "/api/reports/fail" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"msg": "invalid key"}`))
			return
		}
		_, _ = w.Write([]byte(`{"msg": "success", "data": [1, 2]}`))
	}))
	defer server.Close()

	client := NewClient("demo", appconfig.Backend{
		BaseURL:    server.URL,
		PathPrefix: "/api/reports/",
		AuthHeader: "X-Key",
		APIKey:     "secret",
		DataField:  "data",
	})
	ctx := context.Background()

	data, err := client.Call(ctx, http.MethodGet, "snapshot", json.RawMessage(`{"from": "2026-01-01", "limit": 5, "all": true, "skip": null, "ids": [1, 2]}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "[1, 2]" {
		t.Errorf("data = %s, want the data field", data)
	}
	if got.URL.Path != "/api/reports/snapshot" || got.Header.Get("X-Key") != "secret" {
		t.Errorf("request = %s %s key=%q", got.Method, got.URL.Path, got.Header.Get("X-Key"))
	}
	if q := got.URL.Query(); q.Get("from") != "2026-01-01" || q.Get("limit") != "5" || q.Get("all") != "true" ||
		q.Has("skip") || strings.Join(q["ids"], ",") != "1,2" {
		t.Errorf("query = %s", got.URL.RawQuery)
	}

	if _, err := client.Call(ctx, http.MethodPost, "workflows/start", json.RawMessage(`{"name": "x"}`)); err != nil {
		t.Fatal(err)
	}
	if got.Method != http.MethodPost || got.URL.RawQuery != "" || gotBody != `{"name": "x"}` ||
		got.Header.Get("Content-Type") != "application/json" {
		t.Errorf("POST request = %s ?%s body=%s", got.Method, got.URL.RawQuery, gotBody)
	}

	_, err = client.Call(ctx, http.MethodGet, "fail", nil)
	if err == nil || !strings.Contains(err.Error(), "demo backend returned 401") || !strings.Contains(err.Error(), "invalid key") {
		t.Errorf("error = %v, want the status and body", err)
	}
}

func TestCallWholeBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"total": 3}`))
	}))
	defer server.Close()

	client := NewClient("demo", appconfig.Backend{BaseURL: server.URL, PathPrefix: "/"})
	data, err := client.Call(context.Background(), http.MethodGet, "count", nil)
	if err != nil || string(data) != `{"total": 3}` {
		t.Errorf("Call = %s, %v; want the whole body", data, err)
	}
}

func TestPingWithoutHealthEndpoint(t *testing.T) {
	client := NewClient("demo", appconfig.Backend{BaseURL: "http://unused"})
	if err := client.Ping(context.Background()); !errors.Is(err, ErrNoHealthCheck) {
		t.Errorf("Ping = %v, want ErrNoHealthCheck", err)
	}
}
