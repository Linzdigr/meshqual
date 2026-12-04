package api

import (
	"net/http"
	"time"

	"github.com/yvanferez/meshqual/backend/internal/watch"
)

// alerts serves GET /api/alerts: the attack monitor's current alerts and its
// rule catalog. Enabled is false without a database.
func (s *Server) alerts(w http.ResponseWriter, _ *http.Request) {
	out := struct {
		Enabled     bool          `json:"enabled"`
		EvaluatedAt *time.Time    `json:"evaluatedAt,omitempty"`
		Error       string        `json:"error,omitempty"`
		Rules       []watch.Rule  `json:"rules"`
		Alerts      []watch.Alert `json:"alerts"`
	}{Rules: watch.Rules, Alerts: []watch.Alert{}}
	if s.d.Watch != nil {
		out.Enabled = true
		alerts, at, err := s.d.Watch.Snapshot()
		if alerts != nil {
			out.Alerts = alerts
		}
		if !at.IsZero() {
			out.EvaluatedAt = &at
		}
		out.Error = err
	}
	writeJSON(w, http.StatusOK, out)
}
