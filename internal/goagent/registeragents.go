package goagent

import (
	"context"

	"aichatbot/internal/agentrunner"
	"aichatbot/internal/config"
)

// Agent keys, the same in every AgentRegistry map.
const (
	ClaudeKey = "claude"
	SarvamKey = "sarvam"
)

// RegisterRunner registers the runner initiators and the runners they create;
// GetRunner reads only created runners, so each one is created here.
func RegisterRunner(r *agentrunner.AgentRegistry, cfg config.Config) error {
	registrations := []struct {
		name      string
		initiator agentrunner.AgentRunnerInitiator
	}{
		{ClaudeKey, func() agentrunner.AgentRunner {
			agent := &ClaudeAgents{APIKey: cfg.AnthropicAPIKey}
			agent.Login()
			return agent
		}},
	}

	for _, item := range registrations {
		if err := r.RegisterRunnerInitiator(item.name, item.initiator); err != nil {
			return err
		}
		if err := r.RegisterRunner(item.name, item.initiator()); err != nil {
			return err
		}
	}
	return nil
}

// RegisterClientInitiator registers a client initiator per provider. The clients
// it creates are not logged in; call Login before use.
func RegisterClientInitiator(r *agentrunner.AgentRegistry, cfg config.Config) error {
	registrations := []struct {
		name      string
		initiator agentrunner.ClientSessionInitiator
	}{
		{ClaudeKey, func() agentrunner.ClientSession {
			return &ClaudeAgents{APIKey: cfg.AnthropicAPIKey}
		}},
		{SarvamKey, func() agentrunner.ClientSession {
			return &SarvamAgents{APIKey: cfg.SarvamAPIKey}
		}},
	}

	for _, item := range registrations {
		if err := r.RegisterClientInitiator(item.name, item.initiator); err != nil {
			return err
		}
	}
	return nil
}

// RegisterVoiceAgentsInitiator registers the voice agent initiators and the voice agents
// they create; GetVoice reads only created voice agents, so each one is created here.
func RegisterVoiceAgentsInitiator(r *agentrunner.AgentRegistry, cfg config.Config) error {
	registrations := []struct {
		name      string
		initiator agentrunner.VoiceManagerInitiator
	}{
		{SarvamKey, func() agentrunner.AgentVoice {
			agent := &SarvamAgents{APIKey: cfg.SarvamAPIKey}
			agent.Login()
			return agent
		}},
	}

	for _, item := range registrations {
		if err := r.RegisterVoiceAgentsInitiator(item.name, item.initiator); err != nil {
			return err
		}
		if err := r.RegisterVoice(item.name, item.initiator()); err != nil {
			return err
		}
	}
	return nil
}

// RunAgent answers input with the runner registered under name, replying in the question's language.
func RunAgent(ctx context.Context, r *agentrunner.AgentRegistry, name, input string) (string, error) {
	agent, err := r.GetRunner(name)
	if err != nil {
		return "", err
	}
	return agent.Answer(ctx, input, "the same language as the question")
}
