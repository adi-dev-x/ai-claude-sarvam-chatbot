package goagent

import (
	"errors"
	"log"

	"aichatbot/internal/sarvam"
)

// SarvamAgents is the Sarvam speech-to-text and text-to-speech agent.
type SarvamAgents struct {
	APIKey string
	Client *sarvam.Client

	voice *sarvam.VoiceAgent
}

func (sa *SarvamAgents) Initialiser(apiKey string) {
	sa.Client = sarvam.NewClient(apiKey)
	sa.voice = sarvam.NewVoiceAgent(sa.Client)
}

// Login creates the Sarvam client from APIKey.
func (sa *SarvamAgents) Login() {
	sa.Initialiser(sa.APIKey)
}

func (sa *SarvamAgents) Check() {
	log.Printf("sarvam agent logged in: %t", sa.Client != nil)
}

func (sa *SarvamAgents) Logout() {
	sa.Client = nil
	sa.voice = nil
}

func (sa *SarvamAgents) Transcribe(audio []byte, filename string) (string, error) {
	if sa.voice == nil {
		return "", errors.New("sarvam agent is not logged in")
	}
	return sa.voice.Transcribe(audio, filename)
}

func (sa *SarvamAgents) TextToSpeech(text, languageCode string) ([]byte, error) {
	if sa.voice == nil {
		return nil, errors.New("sarvam agent is not logged in")
	}
	return sa.voice.TextToSpeech(text, languageCode)
}
