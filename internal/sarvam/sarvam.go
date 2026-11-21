// Package sarvam calls Sarvam AI speech-to-text, text-to-speech, translation and
// language detection.
package sarvam

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

const (
	sttURL       = "https://api.sarvam.ai/speech-to-text"
	ttsURL       = "https://api.sarvam.ai/text-to-speech"
	translateURL = "https://api.sarvam.ai/translate"
	lidURL       = "https://api.sarvam.ai/text-lid"

	// lidMaxChars is the language-identification input limit.
	lidMaxChars = 1000

	// translateMaxChars is the per-request input limit of sarvam-translate:v1.
	translateMaxChars = 1800

	// ttsMaxChars is the bulbul:v3 per-request text limit.
	ttsMaxChars = 2500
)

// SpeechLanguages are the languages Sarvam text-to-speech can speak, by language code.
var SpeechLanguages = map[string]string{
	"en-IN": "English",
	"hi-IN": "Hindi",
	"ml-IN": "Malayalam",
	"ta-IN": "Tamil",
	"te-IN": "Telugu",
	"kn-IN": "Kannada",
	"bn-IN": "Bengali",
	"gu-IN": "Gujarati",
	"mr-IN": "Marathi",
	"od-IN": "Odia",
	"pa-IN": "Punjabi",
}

// TranslateLanguages are the languages sarvam-translate:v1 translates to and from English.
var TranslateLanguages = map[string]bool{
	"as-IN": true, "bn-IN": true, "brx-IN": true, "doi-IN": true, "en-IN": true,
	"gu-IN": true, "hi-IN": true, "kn-IN": true, "kok-IN": true, "ks-IN": true,
	"mai-IN": true, "ml-IN": true, "mni-IN": true, "mr-IN": true, "ne-IN": true,
	"od-IN": true, "pa-IN": true, "sa-IN": true, "sat-IN": true, "sd-IN": true,
	"ta-IN": true, "te-IN": true, "ur-IN": true,
}

type Transcript struct {
	Transcript   string `json:"transcript"`
	LanguageCode string `json:"language_code"`
}

type Client struct {
	apiKey string
	http   *http.Client
}

func NewClient(apiKey string) *Client {
	return &Client{apiKey: apiKey, http: &http.Client{Timeout: 60 * time.Second}}
}

// Transcribe returns the transcript in the spoken language, with the detected language code.
func (c *Client) Transcribe(audio []byte, filename string) (*Transcript, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	filePart, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return nil, err
	}
	if _, err := filePart.Write(audio); err != nil {
		return nil, err
	}

	_ = writer.WriteField("model", "saaras:v4")
	_ = writer.WriteField("language_code", "unknown")

	if err := writer.Close(); err != nil {
		return nil, err
	}

	req, err := http.NewRequest(http.MethodPost, sttURL, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	var result Transcript
	if err := c.do(req, &result); err != nil {
		return nil, fmt.Errorf("speech-to-text: %w", err)
	}
	return &result, nil
}

// TextToSpeech speaks text in languageCode and returns base64-encoded WAV audio.
func (c *Client) TextToSpeech(text, languageCode string) (string, error) {
	if runes := []rune(text); len(runes) > ttsMaxChars {
		text = string(runes[:ttsMaxChars])
	}

	payload, err := json.Marshal(map[string]interface{}{
		"text":          text,
		"language_code": languageCode,
		"model":         "bulbul:v3",
	})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest(http.MethodPost, ttsURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	var result struct {
		Audios []string `json:"audios"`
	}
	if err := c.do(req, &result); err != nil {
		return "", fmt.Errorf("text-to-speech: %w", err)
	}
	if len(result.Audios) == 0 {
		return "", fmt.Errorf("text-to-speech: Sarvam returned no audio")
	}
	return result.Audios[0], nil
}

// DetectLanguage returns the language code of typed text (e.g. "ml-IN"), or "" when
// Sarvam can't tell.
func (c *Client) DetectLanguage(text string) (string, error) {
	if runes := []rune(text); len(runes) > lidMaxChars {
		text = string(runes[:lidMaxChars])
	}

	payload, err := json.Marshal(map[string]string{"input": text})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequest(http.MethodPost, lidURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	var result struct {
		LanguageCode string `json:"language_code"`
	}
	if err := c.do(req, &result); err != nil {
		return "", fmt.Errorf("language detection: %w", err)
	}
	return result.LanguageCode, nil
}

// Translate converts text from sourceCode to targetCode (e.g. "ml-IN" to "en-IN"). Long
// text is split on line breaks and translated piece by piece.
func (c *Client) Translate(text, sourceCode, targetCode string) (string, error) {
	if sourceCode == targetCode || strings.TrimSpace(text) == "" {
		return text, nil
	}

	var out []string
	for _, chunk := range splitText(text, translateMaxChars) {
		payload, err := json.Marshal(map[string]interface{}{
			"input":                chunk,
			"source_language_code": sourceCode,
			"target_language_code": targetCode,
			"model":                "sarvam-translate:v1",
		})
		if err != nil {
			return "", err
		}
		req, err := http.NewRequest(http.MethodPost, translateURL, bytes.NewReader(payload))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")

		var result struct {
			TranslatedText string `json:"translated_text"`
		}
		if err := c.do(req, &result); err != nil {
			return "", fmt.Errorf("translate: %w", err)
		}
		out = append(out, result.TranslatedText)
	}
	return strings.Join(out, "\n"), nil
}

// splitText breaks text into pieces of at most max runes, preferring line boundaries.
func splitText(text string, max int) []string {
	var chunks []string
	var current []rune
	flush := func() {
		if t := strings.TrimSpace(string(current)); t != "" {
			chunks = append(chunks, t)
		}
		current = current[:0]
	}
	for _, line := range strings.Split(text, "\n") {
		l := []rune(line)
		for len(l) > max { // a single over-long line
			flush()
			chunks = append(chunks, string(l[:max]))
			l = l[max:]
		}
		if len(current)+len(l)+1 > max {
			flush()
		}
		current = append(current, l...)
		current = append(current, '\n')
	}
	flush()
	return chunks
}

func (c *Client) do(req *http.Request, out interface{}) error {
	req.Header.Set("api-subscription-key", c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("Sarvam returned %d: %s", resp.StatusCode, string(message))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
