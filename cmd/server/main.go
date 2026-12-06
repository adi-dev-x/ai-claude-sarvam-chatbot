package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"aichatbot/internal/agentrunner"
	"aichatbot/internal/api"
	"aichatbot/internal/appconfig"
	"aichatbot/internal/backend"
	"aichatbot/internal/chat"
	"aichatbot/internal/config"
	"aichatbot/internal/rag"
	"aichatbot/internal/rtc"
	"aichatbot/internal/sarvam"
	"aichatbot/internal/schedule"
	"aichatbot/internal/webcall"

	"github.com/pion/webrtc/v4"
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

	// Booked calls: the appointments table, and the agents that can place calls (the apps
	// with a WebCall account).
	var bookings *schedule.Service
	if cfg.DatabaseURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		store, err := schedule.OpenPostgres(ctx, cfg.DatabaseURL)
		cancel()
		if err != nil {
			log.Fatal(err)
		}
		bookings = schedule.NewService(store, callingAgents(appsConfig))
		log.Printf("appointments: %d agents can place calls", len(bookings.Agents()))
	}

	// Phase 3: build each configured app. Its RAG service, task backend and the call
	// scheduler become the sources of its tools; a task section gets a Claude assistant,
	// also registered as a runner under the app's name.
	apps := make(map[string]*api.App, len(appsConfig.Apps))
	for name, appConfig := range appsConfig.Apps {
		if appConfig.Task != nil && appConfig.Task.UsesScheduler() && bookings == nil {
			log.Printf("app %q: skipped: its tools book calls, which needs DATABASE_URL", name)
			delete(appsConfig.Apps, name)
			continue
		}
		app := &api.App{Greeting: appConfig.Greeting}
		var sources chat.Sources
		if bookings != nil {
			sources.Scheduler = bookings.Tools(name)
		}
		if r := appConfig.RAG; r != nil {
			ragClient := rag.NewClient(r.BaseURL, r.QueryPath, r.Agent)
			log.Printf("app %q: RAG queries name agent %q", name, r.Agent)
			app.RAG, sources.RAG = ragClient, ragClient
		}
		if task := appConfig.Task; task != nil {
			if task.Backend != nil {
				app.Backend = backend.NewClient(name, *task.Backend)
				sources.Backend = app.Backend
				checkBackend(name, task.Backend.BaseURL, app.Backend)
			}
			bot, err := chat.New(cfg.AnthropicAPIKey, task, sources)
			if err != nil {
				log.Fatalf("app %q: %v", name, err)
			}
			if err := agentrunner.AgentEntries.RegisterRunner(name, bot); err != nil {
				log.Fatal(err)
			}
			app.Assistant = bot
		}
		apps[name] = app
		log.Printf("app %q: chat=%t transcribetask=%t transcriberag=%t",
			name, app.Assistant != nil, app.Assistant != nil, app.RAG != nil)
	}
	handler := api.NewHandler(sarvamClient, apps)
	dialers := map[string]schedule.Dialer{}
	if cfg.WebRTC.Enabled {
		sessions, err := rtc.NewManager(rtcConfig(cfg.WebRTC))
		if err != nil {
			log.Fatalf("webrtc: %v", err)
		}
		handler.EnableRTC(sessions, cfg.WebRTC.Greeting)
		handler.EnableFillers(cfg.WebRTC.FillerAfter)
		log.Printf("webrtc enabled: max %d sessions, ICE servers %v, public IP %q, UDP ports %d-%d",
			cfg.WebRTC.MaxSessions, cfg.WebRTC.ICEServers, cfg.WebRTC.PublicIP, cfg.WebRTC.UDPPortMin, cfg.WebRTC.UDPPortMax)

		if cfg.WebCall.URL != "" {
			dialers = startWebCall(cfg.WebCall, appsConfig, sessions, handler)
		}
	}
	if bookings != nil {
		handler.EnableAppointments(bookings)
		if len(dialers) == 0 {
			log.Printf("appointments: warning: no agent is on WebCall (WEBCALL_URL and apps' webcall sections), so booked calls will fail")
		}
		scheduler := schedule.NewScheduler(bookings.Store(), dialers, schedule.SchedulerConfig{
			MaxAttempts: cfg.Schedule.MaxAttempts,
			RetryDelay:  time.Duration(cfg.Schedule.RetryMinutes) * time.Minute,
		})
		go scheduler.Run(context.Background())
	}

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

// startWebCall signs each app with a webcall section in to the WebCall server with its
// own account. Each answers the calls to it, every caller in a conversation of their own,
// and places the calls booked with it. It returns the agents' dialers, by app name.
func startWebCall(wc config.WebCall, appsConfig *appconfig.Config, sessions *rtc.Manager, handler *api.Handler) map[string]schedule.Dialer {
	dialers := map[string]schedule.Dialer{}
	for name, appConfig := range appsConfig.Apps {
		account := appConfig.WebCall
		if account == nil {
			continue
		}
		mode := account.Mode
		if _, err := handler.NewCallResponder(name, api.CallOptions{Mode: mode}); err != nil {
			log.Fatalf("app %q: webcall: %v", name, err)
		}
		agent := webcall.New(webcall.Config{
			BaseURL: wc.URL, Email: account.Email, Password: account.Password, Name: account.Name, App: name,
		}, sessions, func(caller webcall.Peer) rtc.Responder {
			respond, _ := handler.NewCallResponder(name, api.CallOptions{ // checked above
				Mode: mode, Greeting: wc.Greeting, AppGreeting: true,
				Caller: &chat.Caller{WebCallID: caller.ID, Name: caller.Name},
			})
			return respond
		})
		dialers[name] = scheduledCaller(name, account, agent, handler)
		go func() {
			err := agent.Run(context.Background())
			log.Printf("app %q: webcall agent stopped: %v", name, err)
		}()
	}
	return dialers
}

// scheduledCaller places the calls booked with app name: the agent calls the user, greets
// them with why it is calling, and goes on as a normal call with the app.
func scheduledCaller(name string, account *appconfig.WebCall, agent *webcall.Agent, handler *api.Handler) schedule.Dialer {
	return schedule.DialerFunc(func(ctx context.Context, a schedule.Appointment, answered func(string)) schedule.DialResult {
		greeting := schedule.Greeting(a, account.Name)
		asked := "Please call me back."
		if a.Reason != "" {
			asked = "Please call me back about " + a.Reason + "."
		}
		respond, err := handler.NewCallResponder(name, api.CallOptions{
			Mode: account.Mode, Greeting: greeting,
			Caller: &chat.Caller{WebCallID: a.UserID, Name: a.UserName},
			// So the assistant knows why it called.
			History: []chat.Exchange{{Question: asked, Answer: greeting}},
		})
		if err != nil {
			return schedule.DialResult{Outcome: schedule.OutcomeFailed, Detail: err.Error()}
		}
		r := agent.Dial(ctx, a.UserID, respond, answered)
		return schedule.DialResult{Outcome: r.Outcome, CallID: r.CallID, Detail: r.Detail}
	})
}

// callingAgents are the apps that can place booked calls: those with a WebCall account.
func callingAgents(cfg *appconfig.Config) []schedule.Agent {
	var agents []schedule.Agent
	for name, app := range cfg.Apps {
		if app.WebCall != nil {
			agents = append(agents, schedule.Agent{Name: name, Title: app.WebCall.Name, Description: app.Description})
		}
	}
	return agents
}

// rtcConfig turns the WEBRTC_* settings into the transport's config.
func rtcConfig(c config.WebRTC) rtc.Config {
	out := rtc.Config{
		PublicIP:    c.PublicIP,
		PortMin:     c.UDPPortMin,
		PortMax:     c.UDPPortMax,
		MaxSessions: c.MaxSessions,
		HalfDuplex:  !c.BargeIn,
	}
	for _, url := range c.ICEServers {
		server := webrtc.ICEServer{URLs: []string{url}}
		if strings.HasPrefix(url, "turn:") || strings.HasPrefix(url, "turns:") {
			server.Username, server.Credential = c.ICEUsername, c.ICECredential
		}
		out.ICEServers = append(out.ICEServers, server)
	}
	return out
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
