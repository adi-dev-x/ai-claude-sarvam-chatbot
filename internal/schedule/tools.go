package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"aichatbot/internal/chat"
)

// Tool names, for the "scheduler" source in apps.json.
const (
	ToolListAgents   = "list_agents"
	ToolScheduleCall = "schedule_call"
	ToolListCalls    = "list_scheduled_calls"
	ToolCancelCall   = "cancel_scheduled_call"
)

// errNoCaller is the tool error when the booking would have no one to call.
var errNoCaller = errors.New("calls can only be booked for someone calling on WebCall, and this caller is not; " +
	"tell them to call this assistant from the WebCall app")

// Tools are the scheduler tools for the agent named bookedBy (the central agent): they
// book calls with the other agents for the person on the call, and list or cancel that
// person's bookings.
func (s *Service) Tools(bookedBy string) map[string]chat.LocalTool {
	var agents []Agent
	var names []string
	for _, a := range s.Agents() {
		if a.Name != bookedBy {
			agents = append(agents, a)
			names = append(names, a.Name)
		}
	}
	// The agents it may name; with none (no app has a WebCall account) the enum is left
	// out, as an empty one is not a valid schema, and Book turns every name down.
	agentEnum := ""
	if len(names) > 0 {
		list, _ := json.Marshal(names)
		agentEnum = `"enum":` + string(list) + `,`
	}

	return map[string]chat.LocalTool{
		ToolListAgents: {
			Description: "The agents that can call the user back, with what each one handles. Use it to pick the right agent for what the user wants.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
			Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
				return toJSON(map[string]any{"agents": agents, "now": localTime(s.now())})
			},
		},
		ToolScheduleCall: {
			Description: "Book a call from an agent to the user on this call, at a time they choose. At that time the agent calls them on WebCall " +
				"and opens the call with the reason. Give minutes_from_now for 'in 5 minutes', or time for a clock time (India time). " +
				"Confirm the agent and time with the user from the result.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{` +
				`"agent":{"type":"string",` + agentEnum + `"description":"The agent that will call (see list_agents)"},` +
				`"minutes_from_now":{"type":"integer","minimum":0,"maximum":129600,"description":"Call this many minutes from now, e.g. 1 for 'in a minute'. Give this or time."},` +
				`"time":{"type":"string","description":"Call at this India time, as YYYY-MM-DD HH:MM. Give this or minutes_from_now."},` +
				`"reason":{"type":"string","description":"What the user wants to talk about, in English, as a phrase that completes 'You asked us to call you about ...', e.g. 'the rent owed on your current order'. Empty if they did not say."}` +
				`},"required":["agent","reason"],"additionalProperties":false}`),
			Action: true,
			Run:    s.scheduleCall(bookedBy),
		},
		ToolListCalls: {
			Description: "The calls booked for the user on this call: upcoming ones and the last few that were made, missed or cancelled.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
			Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
				caller := chat.CallerFrom(ctx)
				if caller == nil || caller.WebCallID <= 0 {
					return "", errNoCaller
				}
				list, err := s.store.List(ctx, Filter{UserID: caller.WebCallID, Limit: 10})
				if err != nil {
					return "", err
				}
				calls := make([]map[string]any, 0, len(list))
				for _, a := range list {
					calls = append(calls, s.describe(a))
				}
				return toJSON(map[string]any{"calls": calls, "now": localTime(s.now())})
			},
		},
		ToolCancelCall: {
			Description: "Cancel one of the user's booked calls that has not been made yet, by its id from list_scheduled_calls or schedule_call.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer","description":"The booked call's id"}},"required":["id"],"additionalProperties":false}`),
			Action:      true,
			Run: func(ctx context.Context, input json.RawMessage) (string, error) {
				caller := chat.CallerFrom(ctx)
				if caller == nil || caller.WebCallID <= 0 {
					return "", errNoCaller
				}
				var in struct {
					ID int64 `json:"id"`
				}
				if err := json.Unmarshal(input, &in); err != nil {
					return "", err
				}
				a, err := s.store.Cancel(ctx, in.ID, caller.WebCallID)
				if err != nil {
					return "", err
				}
				return toJSON(map[string]any{"cancelled": s.describe(*a)})
			},
		},
	}
}

func (s *Service) scheduleCall(bookedBy string) func(context.Context, json.RawMessage) (string, error) {
	return func(ctx context.Context, input json.RawMessage) (string, error) {
		caller := chat.CallerFrom(ctx)
		if caller == nil || caller.WebCallID <= 0 {
			return "", errNoCaller
		}
		var in struct {
			Agent          string `json:"agent"`
			MinutesFromNow *int   `json:"minutes_from_now"`
			Time           string `json:"time"`
			Reason         string `json:"reason"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return "", err
		}
		now := s.now()
		var at time.Time
		switch {
		case in.MinutesFromNow != nil && strings.TrimSpace(in.Time) != "":
			return "", errors.New("give minutes_from_now or time, not both")
		case in.MinutesFromNow != nil:
			at = now.Add(time.Duration(*in.MinutesFromNow) * time.Minute)
		case strings.TrimSpace(in.Time) != "":
			var err error
			if at, err = time.ParseInLocation("2006-01-02 15:04", strings.TrimSpace(in.Time), ist); err != nil {
				return "", fmt.Errorf("time must be YYYY-MM-DD HH:MM, e.g. %s", now.In(ist).Format("2006-01-02 15:04"))
			}
		default:
			return "", errors.New("give minutes_from_now or time")
		}
		a, err := s.Book(ctx, Booking{
			Agent: in.Agent, UserID: caller.WebCallID, UserName: caller.Name, At: at, Reason: in.Reason, BookedBy: bookedBy,
		})
		if err != nil {
			return "", err
		}
		return toJSON(map[string]any{"booked": s.describe(*a), "now": localTime(now)})
	}
}

// describe is an appointment as the tools report it.
func (s *Service) describe(a Appointment) map[string]any {
	out := map[string]any{
		"id":     a.ID,
		"agent":  a.Agent,
		"when":   localTime(a.ScheduledAt),
		"status": a.Status,
		"reason": a.Reason,
	}
	if agent, ok := s.agents[a.Agent]; ok {
		out["agent_title"] = agent.Title
	}
	if a.LastError != "" && a.Status != StatusCompleted {
		out["problem"] = a.LastError
	}
	return out
}

func toJSON(v any) (string, error) {
	data, err := json.Marshal(v)
	return string(data), err
}
