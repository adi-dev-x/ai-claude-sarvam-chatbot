package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"aichatbot/internal/chat"
	"aichatbot/internal/rag"
	"aichatbot/internal/rtc"
)

func rtcHandler(t *testing.T, speech Speech, apps map[string]*App) *Handler {
	t.Helper()
	sessions, err := rtc.NewManager(rtc.Config{MaxSessions: 5})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sessions.CloseAll)
	h := NewHandler(speech, apps)
	h.EnableRTC(sessions, "")
	return h
}

// collect gathers the events a responder emits.
type collect []any

func (c *collect) emit(event any) { *c = append(*c, event) }

func TestRTCResponderTyped(t *testing.T) {
	assistant := &fakeAssistant{result: liveDataResult()}
	h := NewHandler(&fakeSpeech{language: "ml-IN"}, nil)
	var events collect
	speech := h.rtcResponder(&App{Assistant: assistant}, "")(context.Background(), rtc.Turn{Text: "how many free?"}, events.emit)

	if speech != nil {
		t.Fatal("typed question without speak got a spoken reply")
	}
	if len(events) != 2 {
		t.Fatalf("events: %#v", events)
	}
	if tr := events[0].(rtcTranscript); tr.Type != "transcript" || tr.Text != "how many free?" || tr.LanguageCode != "ml-IN" {
		t.Fatalf("transcript: %#v", tr)
	}
	answer := events[1].(rtcAnswer)
	if answer.Type != "answer" || answer.Answer != "[en-IN>ml-IN] 12 units are free." || answer.Intent != "live_data" || answer.AudioBase64 != "" {
		t.Fatalf("answer: %#v", answer)
	}
	if assistant.questions[0] != "[ml-IN>en-IN] how many free?" {
		t.Fatalf("assistant asked %q", assistant.questions[0])
	}
}

// wavSpeech is fakeSpeech with text-to-speech that returns a real WAV.
type wavSpeech struct{ fakeSpeech }

func (w *wavSpeech) TextToSpeech(text, language string) (string, error) {
	wav := []byte("RIFF\x00\x00\x00\x00WAVE")
	return base64.StdEncoding.EncodeToString(wav), nil
}

func TestRTCResponderSpoken(t *testing.T) {
	h := NewHandler(&wavSpeech{}, nil)
	var events collect
	speech := h.rtcResponder(&App{Assistant: &fakeAssistant{result: liveDataResult()}}, "")(
		context.Background(), rtc.Turn{Audio: []byte("utterance")}, events.emit)

	// A spoken question gets a spoken reply by default, decoded for the audio track.
	if !strings.HasPrefix(string(speech), "RIFF") {
		t.Fatalf("speech = %q", speech)
	}
	if tr := events[0].(rtcTranscript); tr.Text != "spoken: utterance" || tr.LanguageCode != "ml-IN" {
		t.Fatalf("transcript: %#v", tr)
	}
	if answer := events[1].(rtcAnswer); answer.AudioBase64 != "" || answer.AudioMime != "" {
		t.Fatal("answer event carries the audio")
	}
}

func TestRTCResponderInterrupted(t *testing.T) {
	h := NewHandler(&wavSpeech{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var events collect
	speech := h.rtcResponder(&App{Assistant: &fakeAssistant{result: liveDataResult()}}, "")(ctx, rtc.Turn{Text: "hi"}, events.emit)
	if speech != nil || len(events) != 1 { // the transcript only
		t.Fatalf("speech %q, events %#v", speech, events)
	}
}

func TestRTCOfferRoute(t *testing.T) {
	apps := map[string]*App{
		"irrl":   {Assistant: &fakeAssistant{result: liveDataResult()}},
		"bamboo": {},
	}
	routes := rtcHandler(t, &fakeSpeech{}, apps).Routes("/ai", "*")

	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/ai/nope/rtc/offer", `{"type":"offer","sdp":"v=0"}`, http.StatusNotFound},
		{"/ai/bamboo/rtc/offer", `{"type":"offer","sdp":"v=0"}`, http.StatusNotFound}, // no assistant
		{"/ai/irrl/rtc/offer", `nope`, http.StatusBadRequest},
		{"/ai/irrl/rtc/offer", `{"type":"answer","sdp":"v=0"}`, http.StatusBadRequest},
		{"/ai/irrl/rtc/offer", `{"type":"offer","sdp":"garbage"}`, http.StatusBadRequest},
	} {
		if status, body := post(t, routes, tc.path, "application/json", []byte(tc.body)); status != tc.status {
			t.Errorf("%s %s: %d %v", tc.path, tc.body, status, body)
		}
	}

	// A real offer gets an answer and a session that DELETE closes.
	client, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.CreateDataChannel("chat", nil); err != nil {
		t.Fatal(err)
	}
	offer, _ := client.CreateOffer(nil)
	gathered := webrtc.GatheringCompletePromise(client)
	_ = client.SetLocalDescription(offer)
	<-gathered
	body := `{"type":"offer","sdp":` + quoteJSON(client.LocalDescription().SDP) + `}`
	status, out := post(t, routes, "/ai/irrl/rtc/offer", "application/json", []byte(body))
	if status != http.StatusOK || out["type"] != "answer" || out["sdp"] == "" || out["session_id"] == "" {
		t.Fatalf("offer: %d %v", status, out)
	}
	if err := client.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: out["sdp"].(string)}); err != nil {
		t.Fatal(err)
	}

	del := func(id string) int {
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/ai/rtc/sessions/"+id, nil))
		return w.Code
	}
	if code := del(out["session_id"].(string)); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if code := del(out["session_id"].(string)); code != http.StatusNotFound {
		t.Fatalf("second delete: %d", code)
	}
}

func TestRTCRoutesOffWhenDisabled(t *testing.T) {
	routes := NewHandler(&fakeSpeech{}, map[string]*App{"irrl": {Assistant: &fakeAssistant{}}}).Routes("/ai", "*")
	w := httptest.NewRecorder()
	routes.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ai/irrl/rtc/offer", strings.NewReader(`{}`)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("disabled rtc route: %d", w.Code)
	}
}

func quoteJSON(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", `\r`, "\n", `\n`)
	return `"` + r.Replace(s) + `"`
}

// historyAssistant records the history each question came with.
type historyAssistant struct {
	histories [][]chat.Exchange
}

func (a *historyAssistant) Run(ctx context.Context, req chat.Request) (*chat.Result, error) {
	a.histories = append(a.histories, append([]chat.Exchange(nil), req.History...))
	return &chat.Result{Answer: "answer to " + req.Question}, nil
}

func TestRTCResponderConversation(t *testing.T) {
	assistant := &historyAssistant{}
	h := NewHandler(&fakeSpeech{language: "en-IN"}, map[string]*App{"irrl": {Assistant: assistant}})
	first, err := h.NewResponder("irrl", "")
	if err != nil {
		t.Fatal(err)
	}
	var events collect
	first(context.Background(), rtc.Turn{Text: "income this month?"}, events.emit)
	first(context.Background(), rtc.Turn{Text: "and last month?"}, events.emit)

	// Another session's responder starts its own conversation.
	second, _ := h.NewResponder("irrl", "")
	second(context.Background(), rtc.Turn{Text: "hello"}, events.emit)

	if len(assistant.histories) != 3 {
		t.Fatalf("%d questions", len(assistant.histories))
	}
	if len(assistant.histories[0]) != 0 || len(assistant.histories[2]) != 0 {
		t.Fatalf("a new conversation has history: %v", assistant.histories)
	}
	want := chat.Exchange{Question: "income this month?", Answer: "answer to income this month?"}
	if h := assistant.histories[1]; len(h) != 1 || h[0] != want {
		t.Fatalf("follow-up history = %v", h)
	}

	if _, err := h.NewResponder("nope", ""); err == nil {
		t.Fatal("unknown app accepted")
	}
}

func TestRTCResponderHistoryCapped(t *testing.T) {
	assistant := &historyAssistant{}
	h := NewHandler(&fakeSpeech{language: "en-IN"}, nil)
	respond := h.rtcResponder(&App{Assistant: assistant}, "")
	for i := 0; i < maxHistory+5; i++ {
		respond(context.Background(), rtc.Turn{Text: "q"}, func(any) {})
	}
	if got := len(assistant.histories[len(assistant.histories)-1]); got != maxHistory {
		t.Fatalf("history of %d exchanges, want %d", got, maxHistory)
	}
}

func TestRTCGreeting(t *testing.T) {
	h := NewHandler(&wavSpeech{}, nil)
	var events collect
	speech := h.rtcResponder(&App{Assistant: &historyAssistant{}}, "Hello, how can I help?")(
		context.Background(), rtc.Turn{Opening: true}, events.emit)
	if !strings.HasPrefix(string(speech), "RIFF") {
		t.Fatalf("greeting speech = %q", speech)
	}
	if g := events[0].(rtcGreeting); g.Text != "Hello, how can I help?" {
		t.Fatalf("greeting event %#v", g)
	}
	if speech := h.rtcResponder(&App{Assistant: &historyAssistant{}}, "")(context.Background(), rtc.Turn{Opening: true}, events.emit); speech != nil {
		t.Fatal("spoke without a greeting")
	}
}

func TestUserLabel(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"alice", "Alice Johnson"}: "Alice Johnson (alice)",
		{"", " Bob "}:              "Bob",
		{"x", ""}:                  "(x)",
		{"", "evil\nlog line"}:     "evillog line",
		{"", ""}:                   "",
	} {
		if got := userLabel(in[0], in[1]); got != want {
			t.Errorf("userLabel(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
	}
	if got := userLabel("", strings.Repeat("é", 200)); len([]rune(got)) != maxUserLabel {
		t.Errorf("label not capped: %d runes", len([]rune(got)))
	}
}

// A browser call: the session is labelled with the caller and opens with the greeting.
func TestRTCOfferUserAndGreeting(t *testing.T) {
	sessions, err := rtc.NewManager(rtc.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sessions.CloseAll)
	h := NewHandler(&wavSpeech{}, map[string]*App{"irrl": {Assistant: &fakeAssistant{result: liveDataResult()}}})
	h.EnableRTC(sessions, "Hello there")
	routes := h.Routes("/ai", "*")

	client, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	dc, err := client.CreateDataChannel("chat", nil)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan map[string]any, 16)
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		var e map[string]any
		if json.Unmarshal(msg.Data, &e) == nil {
			events <- e
		}
	})
	offer, _ := client.CreateOffer(nil)
	gathered := webrtc.GatheringCompletePromise(client)
	_ = client.SetLocalDescription(offer)
	<-gathered
	body, _ := json.Marshal(map[string]any{"type": "offer", "sdp": client.LocalDescription().SDP,
		"user": map[string]string{"id": "alice", "name": "Alice Johnson"}})
	status, out := post(t, routes, "/ai/irrl/rtc/offer", "application/json", body)
	if status != http.StatusOK {
		t.Fatalf("offer: %d %v", status, out)
	}
	if err := client.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: out["sdp"].(string)}); err != nil {
		t.Fatal(err)
	}

	seen := map[string]map[string]any{}
	timeout := time.After(10 * time.Second)
	for seen["ready"] == nil || seen["greeting"] == nil {
		select {
		case e := <-events:
			seen[e["type"].(string)] = e
		case <-timeout:
			t.Fatalf("events so far: %v", seen)
		}
	}
	if seen["ready"]["user"] != "Alice Johnson (alice)" || seen["ready"]["session_id"] != out["session_id"] {
		t.Fatalf("ready = %v", seen["ready"])
	}
	if seen["greeting"]["text"] != "Hello there" {
		t.Fatalf("greeting = %v", seen["greeting"])
	}
}

// An app's own greeting opens its calls instead of the global one.
func TestAppGreeting(t *testing.T) {
	h := NewHandler(&wavSpeech{}, map[string]*App{
		"bamboo": {Assistant: &historyAssistant{}, Greeting: "Hi, this is BambooLoops."},
		"irrl":   {Assistant: &historyAssistant{}},
	})
	for app, want := range map[string]string{"bamboo": "Hi, this is BambooLoops.", "irrl": "Hello!"} {
		respond, err := h.NewResponder(app, "Hello!")
		if err != nil {
			t.Fatal(err)
		}
		var events collect
		respond(context.Background(), rtc.Turn{Opening: true}, events.emit)
		if g := events[0].(rtcGreeting); g.Text != want {
			t.Errorf("%s greets with %q, want %q", app, g.Text, want)
		}
	}
}

// ragServer is a RAG service that answers every question with answer and records what
// it was asked.
func ragServer(t *testing.T, answer string) (*rag.Client, *[]string) {
	t.Helper()
	var (
		mu    sync.Mutex
		asked []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Question string `json:"question"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		asked = append(asked, body.Question)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "answer": answer})
	}))
	t.Cleanup(server.Close)
	return rag.NewClient(server.URL, "/api/v1/rag/query", "bamboo"), &asked
}

// A RAG call answers from the RAG service alone, with the same translation and events.
func TestRAGResponder(t *testing.T) {
	client, asked := ragServer(t, "Listings are **free** [Guide.pdf, p. 2].")
	assistant := &fakeAssistant{result: liveDataResult()}
	h := NewHandler(&fakeSpeech{language: "ml-IN"}, map[string]*App{
		"bamboo": {Assistant: assistant, RAG: client, Greeting: "Hi, this is BambooLoops."},
	})
	respond, err := h.NewRAGResponder("bamboo", "Hello!")
	if err != nil {
		t.Fatal(err)
	}

	var events collect
	respond(context.Background(), rtc.Turn{Opening: true}, events.emit)
	respond(context.Background(), rtc.Turn{Text: "are listings free?"}, events.emit)
	respond(context.Background(), rtc.Turn{Text: "and the fee?"}, events.emit)

	if g := events[0].(rtcGreeting); g.Text != "Hi, this is BambooLoops." {
		t.Fatalf("greeting %#v", g)
	}
	var answer rtcAnswer
	for _, e := range events {
		if a, ok := e.(rtcAnswer); ok {
			answer = a
			break
		}
	}
	if answer.Answer != "[en-IN>ml-IN] Listings are free." || answer.AnswerEnglish != "Listings are free." ||
		answer.Intent != chat.IntentKnowledge || len(answer.ToolsUsed) != 0 {
		t.Fatalf("answer %#v", answer)
	}
	// Each question goes to the RAG service on its own, in English; Claude is never asked.
	if want := []string{"[ml-IN>en-IN] are listings free?", "[ml-IN>en-IN] and the fee?"}; strings.Join(*asked, "|") != strings.Join(want, "|") {
		t.Fatalf("RAG asked %q", *asked)
	}
	if len(assistant.questions) != 0 {
		t.Fatalf("Claude was asked %q", assistant.questions)
	}
}

func TestRAGResponderDown(t *testing.T) {
	h := NewHandler(&fakeSpeech{language: "en-IN"}, nil)
	down := rag.NewClient("http://127.0.0.1:1", "/q", "bamboo")
	var events collect
	h.ragResponder(&App{RAG: down}, "")(context.Background(), rtc.Turn{Text: "are listings free?"}, events.emit)
	if answer := events[1].(rtcAnswer); answer.Error == "" {
		t.Fatalf("answer without error: %#v", answer)
	}
}

func TestNewRAGResponderErrors(t *testing.T) {
	h := NewHandler(&fakeSpeech{}, map[string]*App{"irrl": {Assistant: &fakeAssistant{}}})
	if _, err := h.NewRAGResponder("nope", ""); err == nil {
		t.Error("unknown app accepted")
	}
	if _, err := h.NewRAGResponder("irrl", ""); err == nil {
		t.Error("app without RAG accepted")
	}
}

func TestRTCRAGOfferRoute(t *testing.T) {
	client, _ := ragServer(t, "ok")
	apps := map[string]*App{
		"irrl":   {Assistant: &fakeAssistant{result: liveDataResult()}},
		"bamboo": {RAG: client}, // no task section: a RAG call needs none
	}
	routes := rtcHandler(t, &fakeSpeech{}, apps).Routes("/ai", "*")

	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/ai/nope/rtc/rag/offer", `{"type":"offer","sdp":"v=0"}`, http.StatusNotFound},
		{"/ai/irrl/rtc/rag/offer", `{"type":"offer","sdp":"v=0"}`, http.StatusNotFound}, // no RAG
		{"/ai/bamboo/rtc/offer", `{"type":"offer","sdp":"v=0"}`, http.StatusNotFound},   // no assistant
		{"/ai/bamboo/rtc/rag/offer", `nope`, http.StatusBadRequest},
		{"/ai/bamboo/rtc/rag/offer", `{"type":"offer","sdp":"garbage"}`, http.StatusBadRequest},
	} {
		if status, body := post(t, routes, tc.path, "application/json", []byte(tc.body)); status != tc.status {
			t.Errorf("%s %s: %d %v", tc.path, tc.body, status, body)
		}
	}

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if _, err := pc.CreateDataChannel("chat", nil); err != nil {
		t.Fatal(err)
	}
	offer, _ := pc.CreateOffer(nil)
	gathered := webrtc.GatheringCompletePromise(pc)
	_ = pc.SetLocalDescription(offer)
	<-gathered
	body := `{"type":"offer","sdp":` + quoteJSON(pc.LocalDescription().SDP) + `}`
	status, out := post(t, routes, "/ai/bamboo/rtc/rag/offer", "application/json", []byte(body))
	if status != http.StatusOK || out["type"] != "answer" || out["sdp"] == "" || out["session_id"] == "" {
		t.Fatalf("offer: %d %v", status, out)
	}
}
