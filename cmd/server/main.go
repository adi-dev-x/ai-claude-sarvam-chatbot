package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"aichatbot/internal/agentrunner"
	"aichatbot/internal/api"
	"aichatbot/internal/appconfig"
	"aichatbot/internal/backend"
	"aichatbot/internal/chat"
	"aichatbot/internal/config"
	"aichatbot/internal/rag"
	"aichatbot/internal/sarvam"
)

// sarvamAgent is the name the Sarvam client and voice agent are stored under in
// agentrunner.AgentEntries. Claude runners are stored under their app's name.
const sarvamAgent = "sarvam"

func main() {
	agentrunner.AgentEntries = *agentrunner.NewAgentRegistry()
	cfg, err := config.Load(".env")
	if err != nil {
		log.Fatal(err)
	}

	appsConfig, err := appconfig.Load(cfg.AppsConfig)
	if err != nil {
		log.Fatal(err)
	}

	// Phase 1: keep the Sarvam client under its name.
	if err := agentrunner.AgentEntries.StoreClients(sarvamAgent, sarvam.NewClient(cfg.SarvamAPIKey)); err != nil {
		log.Fatal(err)
	}

	// Phase 2: register the stored Sarvam client as a voice agent.
	stored, err := agentrunner.AgentEntries.GetClients(sarvamAgent)
	if err != nil {
		log.Fatal(err)
	}
	sarvamClient, ok := stored.(*sarvam.Client)
	if !ok {
		log.Fatalf("client %q is %T, not *sarvam.Client", sarvamAgent, stored)
	}
	if err := agentrunner.AgentEntries.RegisterVoice(sarvamAgent, sarvam.NewVoiceAgent(sarvamClient)); err != nil {
		log.Fatal(err)
	}

	// Phase 3: build each configured app. An app with a task backend gets a Claude runner,
	// registered under the app's name; an app with a RAG service gets a RAG client.
	apps := make(map[string]*api.App, len(appsConfig.Apps))
	for name, appConfig := range appsConfig.Apps {
		app := &api.App{}
		if task := appConfig.Task; task != nil {
			app.Backend = backend.NewClient(name, task.Backend)
			checkBackend(name, task.Backend.BaseURL, app.Backend)

			bot, err := chat.New(cfg.AnthropicAPIKey, task, app.Backend)
			if err != nil {
				log.Fatalf("app %q: %v", name, err)
			}
			if err := agentrunner.AgentEntries.RegisterRunner(name, bot); err != nil {
				log.Fatal(err)
			}
			if app.Task, err = agentrunner.AgentEntries.GetRunner(name); err != nil {
				log.Fatal(err)
			}
		}
		if r := appConfig.RAG; r != nil {
			app.RAG = rag.NewClient(r.BaseURL, r.QueryPath)
		}
		apps[name] = app
		log.Printf("app %q: transcribetask=%t transcriberag=%t", name, app.Task != nil, app.RAG != nil)
	}
	handler := api.NewHandler(sarvamClient, apps)

	server := &http.Server{
		Addr:              cfg.Host + ":" + cfg.Port,
		Handler:           handler.Routes(cfg.APIPrefix, cfg.AllowedOrigin),
		ReadHeaderTimeout: 10 * time.Second,
		// Speech-to-text, the Claude tool loop and text-to-speech can take a while on broad questions.
		WriteTimeout: 3 * time.Minute,
	}
	log.Printf("ai-chatbot listening on %s%s", server.Addr, cfg.APIPrefix)
	log.Fatal(server.ListenAndServe())
}

// checkBackend logs whether an app's task backend answers its health endpoint. Not fatal:
// the backend may start after the chatbot, and /health reports it.
func checkBackend(name, baseURL string, client *backend.Client) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	switch err := client.Ping(ctx); {
	case err == nil:
		log.Printf("app %q: connected to backend at %s", name, baseURL)
	case errors.Is(err, backend.ErrNoHealthCheck):
	default:
		log.Printf("warning: app %q: backend not reachable at %s: %v", name, baseURL, err)
	}
}
