package api

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"aichatbot/internal/schedule"
)

// EnableAppointments adds the appointment routes, served by svc.
func (h *Handler) EnableAppointments(svc *schedule.Service) {
	h.appointments = svc
}

// bookRequest is the body of POST {prefix}/appointments.
type bookRequest struct {
	Agent    string `json:"agent"`
	UserID   int64  `json:"user_id"`
	UserName string `json:"user_name"`
	// At is RFC 3339, e.g. 2026-12-03T15:30:00+05:30; or give MinutesFromNow.
	At             string `json:"at"`
	MinutesFromNow *int   `json:"minutes_from_now"`
	Reason         string `json:"reason"`
}

// bookAppointment books a call from an agent to a WebCall user.
func (h *Handler) bookAppointment(w http.ResponseWriter, r *http.Request) {
	var req bookRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	var at time.Time
	switch {
	case req.MinutesFromNow != nil && req.At != "":
		writeError(w, http.StatusBadRequest, "give at or minutes_from_now, not both")
		return
	case req.MinutesFromNow != nil:
		if *req.MinutesFromNow < 0 {
			writeError(w, http.StatusBadRequest, "minutes_from_now must be 0 or more")
			return
		}
		at = time.Now().Add(time.Duration(*req.MinutesFromNow) * time.Minute)
	default:
		var err error
		if at, err = time.Parse(time.RFC3339, req.At); err != nil {
			writeError(w, http.StatusBadRequest, "at must be an RFC 3339 time, e.g. 2026-12-03T15:30:00+05:30 (or give minutes_from_now)")
			return
		}
	}
	a, err := h.appointments.Book(r.Context(), schedule.Booking{
		Agent: req.Agent, UserID: req.UserID, UserName: req.UserName, At: at, Reason: req.Reason, BookedBy: "api",
	})
	if err != nil {
		h.appointmentError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, a)
}

// listAppointments lists appointments, newest first: ?user_id=, ?status=scheduled,calling
// and ?limit= (at most 200).
func (h *Handler) listAppointments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var f schedule.Filter
	if v := q.Get("user_id"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "user_id must be a WebCall user id")
			return
		}
		f.UserID = id
	}
	if v := q.Get("status"); v != "" {
		f.Statuses = strings.Split(v, ",")
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "limit must be 1-200")
			return
		}
		f.Limit = n
	}
	list, err := h.appointments.Store().List(r.Context(), f)
	if err != nil {
		h.appointmentError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"appointments": list})
}

func (h *Handler) getAppointment(w http.ResponseWriter, r *http.Request) {
	id, ok := appointmentID(w, r)
	if !ok {
		return
	}
	a, err := h.appointments.Store().Get(r.Context(), id)
	if err != nil {
		h.appointmentError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// cancelAppointment cancels a call that has not been made yet.
func (h *Handler) cancelAppointment(w http.ResponseWriter, r *http.Request) {
	id, ok := appointmentID(w, r)
	if !ok {
		return
	}
	a, err := h.appointments.Store().Cancel(r.Context(), id, 0)
	if err != nil {
		h.appointmentError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func appointmentID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid appointment id")
		return 0, false
	}
	return id, true
}

func (h *Handler) appointmentError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, schedule.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, schedule.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, schedule.ErrNotCancellable):
		writeError(w, http.StatusConflict, err.Error())
	default:
		log.Printf("appointments: %v", err)
		writeError(w, http.StatusInternalServerError, "Appointments are unavailable")
	}
}
