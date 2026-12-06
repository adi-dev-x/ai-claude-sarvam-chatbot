package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"aichatbot/internal/appconfig"
	"aichatbot/internal/backend"
	"aichatbot/internal/chat"
	"aichatbot/internal/rag"
	"aichatbot/internal/sarvam"
)

// fakeSpeech stands in for Sarvam. Typed text is detected as language; translation tags
// the text with the language pair so tests can see each step.
type fakeSpeech struct {
	mu       sync.Mutex
	language string
	spoken   int
}

func (f *fakeSpeech) Transcribe(audio []byte, filename string) (*sarvam.Transcript, error) {
	return &sarvam.Transcript{Transcript: "spoken: " + string(audio), LanguageCode: "ml-IN"}, nil
}

func (f *fakeSpeech) DetectLanguage(text string) (string, error) { return f.language, nil }

func (f *fakeSpeech) Translate(text, source, target string) (string, error) {
	if source == target {
		return text, nil
	}
	return "[" + source + ">" + target + "] " + text, nil
}

func (f *fakeSpeech) TextToSpeech(text, language string) (string, error) {
	f.mu.Lock()
	f.spoken++
	f.mu.Unlock()
	return "AUDIO(" + language + ")", nil
}

// fakeAssistant answers every question with result, or fails with err.
type fakeAssistant struct {
	mu        sync.Mutex
	questions []string
	result    *chat.Result
	err       error
}

func (f *fakeAssistant) Run(ctx context.Context, req chat.Request) (*chat.Result, error) {
	f.mu.Lock()
	f.questions = append(f.questions, req.Question)
	f.mu.Unlock()
	return f.result, f.err
}

func liveDataResult() *chat.Result {
	return &chat.Result{
		Answer:    "12 units are free.",
		Intent:    chat.IntentLiveData,
		ToolCalls: []chat.ToolCall{{Name: "fleet_status", Source: "backend", OK: true}},
	}
}

func post(t *testing.T, routes http.Handler, path, contentType string, body []byte) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	routes.ServeHTTP(w, req)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: response is not JSON: %s", path, w.Body)
	}
	return w.Code, out
}

func audioForm(t *testing.T, fields map[string]string) ([]byte, string) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	file, _ := form.CreateFormFile("audio", "q.wav")
	_, _ = file.Write([]byte("question"))
	for name, value := range fields {
		_ = form.WriteField(name, value)
	}
	_ = form.Close()
	return body.Bytes(), form.FormDataContentType()
}

func TestChatTyped(t *testing.T) {
	speech := &fakeSpeech{language: "en-IN"}
	assistant := &fakeAssistant{result: liveDataResult()}
	routes := NewHandler(speech, map[string]*App{"irrl": {Assistant: assistant}}).Routes("/irrl/ai", "*")

	code, out := post(t, routes, "/irrl/ai/irrl/chat", "application/json", []byte(`{"text": "How many units are free?"}`))
	if code != http.StatusOK || out["answer"] != "12 units are free." || out["intent"] != "live_data" {
		t.Fatalf("got %d %v", code, out)
	}
	tools, _ := out["tools_used"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "fleet_status" {
		t.Errorf("tools_used = %v", out["tools_used"])
	}
	if _, ok := out["audio_base64"]; ok || speech.spoken != 0 {
		t.Errorf("typed question was spoken by default: %v", out)
	}
	if assistant.questions[0] != "How many units are free?" {
		t.Errorf("assistant got %q", assistant.questions)
	}
}

func TestChatSpeakAndTranslate(t *testing.T) {
	speech := &fakeSpeech{language: "ml-IN"}
	routes := NewHandler(speech, map[string]*App{"irrl": {Assistant: &fakeAssistant{result: liveDataResult()}}}).Routes("", "*")

	code, out := post(t, routes, "/irrl/chat", "application/json", []byte(`{"text": "ചോദ്യം", "speak": true}`))
	if code != http.StatusOK || out["reply_language_code"] != "ml-IN" ||
		out["question_english"] != "[ml-IN>en-IN] ചോദ്യം" || out["answer"] != "[en-IN>ml-IN] 12 units are free." ||
		out["audio_base64"] != "AUDIO(ml-IN)" || out["audio_mime"] != "audio/wav" {
		t.Errorf("got %d %v", code, out)
	}
}

func TestChatAudio(t *testing.T) {
	speech := &fakeSpeech{}
	routes := NewHandler(speech, map[string]*App{"irrl": {Assistant: &fakeAssistant{result: liveDataResult()}}}).Routes("", "*")

	body, contentType := audioForm(t, nil)
	code, out := post(t, routes, "/irrl/chat", contentType, body)
	if code != http.StatusOK || out["transcript"] != "spoken: question" || out["audio_base64"] != "AUDIO(ml-IN)" {
		t.Errorf("spoken question: got %d %v, want a spoken reply", code, out)
	}

	body, contentType = audioForm(t, map[string]string{"speak": "false"})
	if code, out = post(t, routes, "/irrl/chat", contentType, body); code != http.StatusOK || out["audio_base64"] != nil {
		t.Errorf("speak=false: got %d %v, want no audio", code, out)
	}

	body, contentType = audioForm(t, map[string]string{"speak": "maybe"})
	if code, out = post(t, routes, "/irrl/chat", contentType, body); code != http.StatusBadRequest {
		t.Errorf("speak=maybe: got %d %v, want 400", code, out)
	}
}

// TestChatAssistantError: a failure after some tool calls still reports them, with the
// error, as the existing endpoints do for failed steps.
func TestChatAssistantError(t *testing.T) {
	partial := &chat.Result{
		Intent:    chat.IntentLiveData,
		ToolCalls: []chat.ToolCall{{Name: "fleet_status", Source: "backend", Error: "irrl backend unreachable"}},
	}
	routes := NewHandler(&fakeSpeech{language: "en-IN"}, map[string]*App{
		"irrl": {Assistant: &fakeAssistant{result: partial, err: errors.New("chat failed: timeout")}},
	}).Routes("", "*")

	code, out := post(t, routes, "/irrl/chat", "application/json", []byte(`{"text": "Free units?"}`))
	tools, _ := out["tools_used"].([]any)
	if code != http.StatusOK || out["error"] != "chat failed: timeout" || len(tools) != 1 || out["answer"] != "" {
		t.Errorf("got %d %v", code, out)
	}
}

// TestTranscribeTaskContract: the existing endpoint keeps its response fields and always speaks.
func TestTranscribeTaskContract(t *testing.T) {
	speech := &fakeSpeech{language: "en-IN"}
	routes := NewHandler(speech, map[string]*App{"irrl": {Assistant: &fakeAssistant{result: liveDataResult()}}}).Routes("/irrl/ai", "*")

	code, out := post(t, routes, "/irrl/ai/irrl/transcribetask", "application/json", []byte(`{"text": "Free units?", "speak": false}`))
	if code != http.StatusOK {
		t.Fatalf("got %d %v", code, out)
	}
	var keys []string
	for key := range out {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	want := "answer,answer_english,audio_base64,audio_mime,language_code,question_english,reply_language_code,transcript"
	if strings.Join(keys, ",") != want {
		t.Errorf("fields = %v, want %s", keys, want)
	}
	if out["audio_base64"] != "AUDIO(en-IN)" || out["answer"] != "12 units are free." {
		t.Errorf("got %v", out)
	}
}

func TestTranscribeRAG(t *testing.T) {
	var asked, agent string
	ragServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Question string `json:"question"`
			Agent    string `json:"agent"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		asked, agent = body.Question, body.Agent
		_, _ = w.Write([]byte(`{"success": true, "answer": "Listings are **free** [Guide.pdf, p. 2]."}`))
	}))
	defer ragServer.Close()

	routes := NewHandler(&fakeSpeech{language: "en-IN"}, map[string]*App{
		"bamboo": {RAG: rag.NewClient(ragServer.URL, "/api/v1/rag/query", "bamboo")},
	}).Routes("", "*")

	code, out := post(t, routes, "/bamboo/transcriberag", "application/json", []byte(`{"text": "Are listings free?"}`))
	if code != http.StatusOK || asked != "Are listings free?" || out["answer"] != "Listings are free." || out["audio_base64"] != "AUDIO(en-IN)" {
		t.Errorf("got %d %v (asked %q)", code, out, asked)
	}
	if agent != "bamboo" {
		t.Errorf("RAG query named agent %q, want bamboo", agent)
	}
}

// TestRoutes checks that the {app} segment picks the app and that an app only answers the
// endpoints it is configured for.
func TestRoutes(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data": []}`))
	}))
	defer healthy.Close()

	h := NewHandler(&fakeSpeech{}, map[string]*App{
		"bamboo": {RAG: rag.NewClient("http://unused", "/q", "bamboo")},
		"irrl":   {Backend: backend.NewClient("irrl", appconfig.Backend{BaseURL: healthy.URL, PathPrefix: "/", HealthEndpoint: "ping"})},
		"other":  {Backend: backend.NewClient("other", appconfig.Backend{BaseURL: "http://unused"})},
	})
	routes := h.Routes("/irrl/ai", "*")

	tests := []struct {
		method, path string
		status       int
		body         string
	}{
		{"POST", "/irrl/ai/nope/chat", http.StatusNotFound, `unknown app \"nope\"`},
		{"POST", "/irrl/ai/nope/transcribetask", http.StatusNotFound, `unknown app \"nope\"`},
		{"POST", "/irrl/ai/nope/transcriberag", http.StatusNotFound, `unknown app \"nope\"`},
		{"POST", "/irrl/ai/bamboo/chat", http.StatusNotFound, `app \"bamboo\" has no task section`},
		{"POST", "/irrl/ai/bamboo/transcribetask", http.StatusNotFound, `app \"bamboo\" has no task section`},
		{"POST", "/irrl/ai/irrl/transcriberag", http.StatusNotFound, `app \"irrl\" has no RAG service`},
		{"GET", "/irrl/ai/irrl/chat", http.StatusMethodNotAllowed, ""},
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

	h := NewHandler(&fakeSpeech{}, map[string]*App{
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

// TestChatConcurrent runs many questions at once; with -race it checks that requests share
// no mutable state.
func TestChatConcurrent(t *testing.T) {
	speech := &fakeSpeech{language: "en-IN"}
	assistant := &fakeAssistant{result: liveDataResult()}
	routes := NewHandler(speech, map[string]*App{"irrl": {Assistant: assistant}}).Routes("", "*")

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, out := post(t, routes, "/irrl/chat", "application/json", []byte(`{"text": "Free units?", "speak": true}`))
			if code != http.StatusOK || out["answer"] != "12 units are free." {
				t.Errorf("got %d %v", code, out)
			}
		}()
	}
	wg.Wait()
	if len(assistant.questions) != 20 || speech.spoken != 20 {
		t.Errorf("questions = %d, spoken = %d", len(assistant.questions), speech.spoken)
	}
}
