package main

import (
	"context"
	"log"
	"net/http"
	"time"

	"aichatbot/internal/agentrunner"
	"aichatbot/internal/api"
	"aichatbot/internal/backend"
	"aichatbot/internal/chat"
	"aichatbot/internal/config"
	"aichatbot/internal/rag"
	"aichatbot/internal/sarvam"
)

// Names the provider clients and agents are stored under in agentrunner.AgentEntries.
const (
	sarvamAgent = "sarvam"
	claudeAgent = "claude"
)

func main() {
	agentrunner.AgentEntries = *agentrunner.NewAgentRegistry()
	cfg, err := config.Load(".env")
	if err != nil {
		log.Fatal(err)
	}

	reports := backend.NewClient(cfg.BackendURL, cfg.BackendAPIKey)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := reports.Ping(ctx); err != nil {
		// Not fatal: the rental app may start after the chatbot. /health reports it.
		log.Printf("warning: rental app reports not reachable at %s: %v", cfg.BackendURL, err)
	} else {
		log.Printf("connected to rental app reports at %s", cfg.BackendURL)
	}
	cancel()

	bot, err := chat.New(cfg.AnthropicAPIKey, reports)
	if err != nil {
		log.Fatal(err)
	}

	// Phase 1: keep each provider's client under its name.
	if err := agentrunner.AgentEntries.StoreClients(sarvamAgent, sarvam.NewClient(cfg.SarvamAPIKey)); err != nil {
		log.Fatal(err)
	}
	if err := agentrunner.AgentEntries.StoreClients(claudeAgent, bot); err != nil {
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

	// Phase 3: register the stored Claude bot as a runner agent.
	stored, err = agentrunner.AgentEntries.GetClients(claudeAgent)
	if err != nil {
		log.Fatal(err)
	}
	claudeBot, ok := stored.(*chat.Bot)
	if !ok {
		log.Fatalf("client %q is %T, not *chat.Bot", claudeAgent, stored)
	}
	if err := agentrunner.AgentEntries.RegisterRunner(claudeAgent, claudeBot); err != nil {
		log.Fatal(err)
	}

	runner, err := agentrunner.AgentEntries.GetRunner(claudeAgent)
	if err != nil {
		log.Fatal(err)
	}
	handler := api.NewHandler(sarvamClient, runner, reports, rag.NewClient(cfg.RAGURL))

	server := &http.Server{
		Addr:              cfg.Host + ":" + cfg.Port,
		Handler:           handler.Routes(cfg.AllowedOrigin),
		ReadHeaderTimeout: 10 * time.Second,
		// Speech-to-text, the Claude tool loop and text-to-speech can take a while on broad questions.
		WriteTimeout: 3 * time.Minute,
	}
	log.Printf("ai-chatbot listening on %s", server.Addr)
	log.Fatal(server.ListenAndServe())
}
