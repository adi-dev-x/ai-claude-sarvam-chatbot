package sarvam

import "encoding/base64"

// VoiceAgent offers the client through the agentrunner.AgentVoice methods:
// the transcript as plain text and speech as raw WAV bytes.
type VoiceAgent struct {
	client *Client
}

func NewVoiceAgent(client *Client) *VoiceAgent {
	return &VoiceAgent{client: client}
}

// Transcribe returns only the transcript; use Client.Transcribe for the detected language.
func (v *VoiceAgent) Transcribe(audio []byte, filename string) (string, error) {
	result, err := v.client.Transcribe(audio, filename)
	if err != nil {
		return "", err
	}
	return result.Transcript, nil
}

func (v *VoiceAgent) TextToSpeech(text, languageCode string) ([]byte, error) {
	audioBase64, err := v.client.TextToSpeech(text, languageCode)
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(audioBase64)
}
