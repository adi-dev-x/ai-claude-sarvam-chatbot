// Package config loads settings from the environment, with a .env file as fallback.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	// AppsConfig is the JSON file defining each app's task backend, tools and RAG service.
	// It can reference other variables, e.g. BACKEND_URL, BACKEND_API_KEY and RAG_URL.
	AppsConfig string

	// APIPrefix is put before every route, e.g. "/irrl/ai" gives /irrl/ai/{app}/transcribetask.
	// It starts with "/" and has no trailing "/", or is empty.
	APIPrefix string

	Host          string
	Port          string
	AllowedOrigin string

	SarvamAPIKey    string
	AnthropicAPIKey string

	WebRTC  WebRTC
	WebCall WebCall

	// DatabaseURL is the PostgreSQL database for booked calls (appointments); empty
	// turns scheduling off.
	DatabaseURL string
	Schedule    Schedule
}

// Schedule tunes how booked calls are placed.
type Schedule struct {
	// MaxAttempts is how many times a call is tried before it counts as missed.
	MaxAttempts int
	// RetryMinutes is the wait between attempts.
	RetryMinutes int
}

// WebCall is the WebCall server the agents are on. Each agent's account is the webcall
// section of its app in the apps config.
type WebCall struct {
	// URL is the WebCall server, e.g. http://localhost:8080; empty leaves the agents off.
	URL string
	// Greeting is spoken when a call to an agent connects, unless the app has its own;
	// empty for none.
	Greeting string
}

// WebRTC configures the WebRTC voice channel ({prefix}/{app}/rtc/offer).
type WebRTC struct {
	Enabled bool
	// ICEServers are STUN/TURN URLs, e.g. "stun:stun.example.com:3478" or
	// "turn:turn.example.com:3478?transport=udp". ICEUsername and ICECredential apply to
	// the TURN ones.
	ICEServers    []string
	ICEUsername   string
	ICECredential string
	// PublicIP is advertised to clients when the server is behind 1:1 NAT.
	PublicIP string
	// UDPPortMin and UDPPortMax bound the media ports (both 0: any).
	UDPPortMin, UDPPortMax uint16
	// MaxSessions caps concurrent sessions (0: no limit).
	MaxSessions int
	// Greeting is spoken when a browser call ({app}/rtc/offer) connects; empty for none.
	Greeting string
	// BargeIn lets callers interrupt the assistant by speaking up or asking something new;
	// false makes them wait until it has finished.
	BargeIn bool
	// FillerAfter is how long a caller waits for an answer before the assistant says
	// "one moment, let me check that" (and more on a long wait); 0 for silence.
	FillerAfter time.Duration
}

// Load reads envFile (if present) without overriding variables already set in the
// environment, then builds the Config.
func Load(envFile string) (Config, error) {
	loadEnv(envFile)

	cfg := Config{
		AppsConfig: getenv("APPS_CONFIG", "config/apps.json"),
		APIPrefix:  routePrefix(getenv("API_PREFIX", "/ai")),

		Host:          getenv("HOST", "0.0.0.0"),
		Port:          getenv("SERVER_PORT", "5090"),
		AllowedOrigin: getenv("ALLOWED_ORIGIN", "*"),

		SarvamAPIKey:    os.Getenv("SARVAM_API_KEY"),
		AnthropicAPIKey: os.Getenv("ANTHROPIC_API_KEY"),

		WebRTC: WebRTC{
			ICEServers:    splitList(os.Getenv("WEBRTC_ICE_SERVERS")),
			ICEUsername:   os.Getenv("WEBRTC_ICE_USERNAME"),
			ICECredential: os.Getenv("WEBRTC_ICE_CREDENTIAL"),
			PublicIP:      strings.TrimSpace(os.Getenv("WEBRTC_PUBLIC_IP")),
			Greeting:      getenvAllowEmpty("WEBRTC_GREETING", defaultGreeting),
		},
	}

	cfg.WebCall = WebCall{
		URL:      strings.TrimSpace(os.Getenv("WEBCALL_URL")),
		Greeting: getenvAllowEmpty("WEBCALL_GREETING", defaultGreeting),
	}
	cfg.DatabaseURL = strings.TrimSpace(os.Getenv("DATABASE_URL"))

	var err error
	if cfg.WebRTC.Enabled, err = strconv.ParseBool(getenv("WEBRTC_ENABLED", "true")); err != nil {
		return cfg, fmt.Errorf("WEBRTC_ENABLED: %w", err)
	}
	if cfg.WebRTC.BargeIn, err = strconv.ParseBool(getenv("WEBRTC_BARGE_IN", "true")); err != nil {
		return cfg, fmt.Errorf("WEBRTC_BARGE_IN: %w", err)
	}
	fillerMS, err := strconv.Atoi(getenv("WEBRTC_FILLER_MS", "800"))
	if err != nil || fillerMS < 0 {
		return cfg, fmt.Errorf("WEBRTC_FILLER_MS must be a number of milliseconds >= 0")
	}
	cfg.WebRTC.FillerAfter = time.Duration(fillerMS) * time.Millisecond
	if cfg.WebRTC.MaxSessions, err = strconv.Atoi(getenv("WEBRTC_MAX_SESSIONS", "50")); err != nil || cfg.WebRTC.MaxSessions < 0 {
		return cfg, fmt.Errorf("WEBRTC_MAX_SESSIONS must be a number >= 0")
	}
	for name, port := range map[string]*uint16{
		"WEBRTC_UDP_PORT_MIN": &cfg.WebRTC.UDPPortMin,
		"WEBRTC_UDP_PORT_MAX": &cfg.WebRTC.UDPPortMax,
	} {
		n, err := strconv.ParseUint(getenv(name, "0"), 10, 16)
		if err != nil {
			return cfg, fmt.Errorf("%s must be a port number", name)
		}
		*port = uint16(n)
	}
	if cfg.WebCall.URL != "" && !cfg.WebRTC.Enabled {
		return cfg, fmt.Errorf("WEBCALL_URL needs WEBRTC_ENABLED=true")
	}
	for name, field := range map[string]*int{
		"SCHEDULE_MAX_ATTEMPTS":  &cfg.Schedule.MaxAttempts,
		"SCHEDULE_RETRY_MINUTES": &cfg.Schedule.RetryMinutes,
	} {
		def := map[string]string{"SCHEDULE_MAX_ATTEMPTS": "3", "SCHEDULE_RETRY_MINUTES": "2"}[name]
		n, err := strconv.Atoi(getenv(name, def))
		if err != nil || n < 1 {
			return cfg, fmt.Errorf("%s must be a number >= 1", name)
		}
		*field = n
	}
	if (cfg.WebRTC.UDPPortMin == 0) != (cfg.WebRTC.UDPPortMax == 0) || cfg.WebRTC.UDPPortMin > cfg.WebRTC.UDPPortMax {
		return cfg, fmt.Errorf("set both WEBRTC_UDP_PORT_MIN and WEBRTC_UDP_PORT_MAX, min <= max")
	}

	var missing []string
	for name, value := range map[string]string{
		"SARVAM_API_KEY":    cfg.SarvamAPIKey,
		"ANTHROPIC_API_KEY": cfg.AnthropicAPIKey,
	} {
		if value == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return cfg, fmt.Errorf("missing required settings: %s", strings.Join(missing, ", "))
	}
	return cfg, nil
}

// routePrefix normalises prefix to "/a/b", or "" for the root.
func routePrefix(prefix string) string {
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		return ""
	}
	return "/" + prefix
}

// splitList splits a comma-separated value, dropping blanks.
func splitList(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// defaultGreeting opens every call unless WEBRTC_GREETING / WEBCALL_GREETING say otherwise.
const defaultGreeting = "Hello! How can I help you?"

// getenvAllowEmpty is getenv, except that a variable set to "" means empty, not the fallback.
func getenvAllowEmpty(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return strings.TrimSpace(value)
	}
	return fallback
}

func getenv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// loadEnv reads KEY=VALUE lines from path without overriding variables
// that are already set in the environment.
func loadEnv(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}

	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}

		key = strings.TrimSpace(strings.TrimPrefix(key, "export "))
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, value)
		}
	}
}
