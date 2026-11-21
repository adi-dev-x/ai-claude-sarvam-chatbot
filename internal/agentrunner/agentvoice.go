package agentrunner

import (
	"errors"
)

type AgentVoice interface {
	Transcribe(audio []byte, filename string) (string, error)
	TextToSpeech(text, languageCode string) ([]byte, error)
}

type VoiceManagerInitiator func() AgentVoice

func (m *AgentRegistry) RegisterVoice(name string, agent AgentVoice) error {
	if name == "" {
		return errors.New("agent name is required")
	}
	if agent == nil {
		return errors.New("agent cannot be nil")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.voiceagentsinstances[name] = agent
	return nil
}

func (m *AgentRegistry) GetVoice(name string) (AgentVoice, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	agent, ok := m.voiceagentsinstances[name]
	if !ok {
		return nil, errors.New("voice agent not found: " + name)
	}

	return agent, nil
}

func (m *AgentRegistry) DeleteVoice(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.voiceagentsinitiator, name)
}
