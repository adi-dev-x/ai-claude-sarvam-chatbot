package agentrunner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// AgentRunner answers a business question in replyLanguage (e.g. "Malayalam").
type AgentRunner interface {
	Answer(ctx context.Context, question, replyLanguage string) (string, error)
}
type AgentRunnerInitiator func() AgentRunner

// Registry holds factories and caches created instances.
type AgentRegistry struct {
	mu              sync.Mutex
	runnerinitiator map[string]AgentRunnerInitiator
	runnerinstances map[string]AgentRunner

	clientinitiator map[string]ClientSessionInitiator
	clientinstances map[string]ClientSession
	clients         map[string]any

	///
	voiceagentsinstances map[string]AgentVoice
	voiceagentsinitiator map[string]VoiceManagerInitiator
}

var AgentEntries AgentRegistry

func NewAgentRegistry() *AgentRegistry {
	return &AgentRegistry{
		runnerinitiator: make(map[string]AgentRunnerInitiator),
		runnerinstances: make(map[string]AgentRunner),

		clients:         make(map[string]any),
		clientinitiator: make(map[string]ClientSessionInitiator),
		clientinstances: make(map[string]ClientSession),

		voiceagentsinstances: make(map[string]AgentVoice),
		voiceagentsinitiator: make(map[string]VoiceManagerInitiator),
	}
}

func (r *AgentRegistry) RegisterRunnerInitiator(
	name string,
	initiator AgentRunnerInitiator,

) error {
	name = strings.TrimSpace(name)

	if name == "" {
		return errors.New("agent name cannot be empty")
	}
	if initiator == nil {
		return errors.New("agent initiator cannot be nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.runnerinitiator[name]; exists {
		return fmt.Errorf("agent %q already registered", name)
	}

	r.runnerinitiator[name] = initiator
	return nil

}
func (r *AgentRegistry) RegisterClientInitiator(
	name string,
	initiator ClientSessionInitiator,

) error {
	name = strings.TrimSpace(name)

	if name == "" {
		return errors.New("agent name cannot be empty")
	}
	if initiator == nil {
		return errors.New("agent initiator cannot be nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.clientinitiator[name]; exists {
		return fmt.Errorf("agent %q already registered", name)
	}

	r.clientinitiator[name] = initiator
	return nil

}
func (r *AgentRegistry) RegisterVoiceAgentsInitiator(
	name string,
	initiator VoiceManagerInitiator,

) error {
	name = strings.TrimSpace(name)

	if name == "" {
		return errors.New("agent name cannot be empty")
	}
	if initiator == nil {
		return errors.New("agent initiator cannot be nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.voiceagentsinitiator[name]; exists {
		return fmt.Errorf("agent %q already registered", name)
	}

	r.voiceagentsinitiator[name] = initiator
	return nil

}

func (r *AgentRegistry) RegisterRunner(name string, agent AgentRunner) error {
	if name == "" {
		return errors.New("agent name is required")
	}
	if agent == nil {
		return errors.New("agent cannot be nil")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.runnerinstances[name] = agent
	return nil
}

func (r *AgentRegistry) GetRunner(name string) (AgentRunner, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	agent, ok := r.runnerinstances[name]
	if !ok {
		return nil, errors.New("runner agent not found: " + name)
	}

	return agent, nil
}
