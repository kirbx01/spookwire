package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/kirbx01/spookwire/internal/capture"
	"github.com/kirbx01/spookwire/internal/report"
)

type StatsSource interface {
	Stats() capture.Stats
}

type Pinger interface {
	Ping(ctx context.Context) error
}

type AdminOptions struct {
	Pinger     Pinger
	Stats      StatsSource
	Shadow     *report.Aggregator
	ShadowMeta report.Meta
	Started    time.Time
}

type metrics struct {
	UptimeSeconds float64        `json:"uptime_seconds"`
	Capture       capture.Stats  `json:"capture"`
	Shadow        *report.Report `json:"shadow,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func NewAdmin(o AdminOptions) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if o.Pinger != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if err := o.Pinger.Ping(ctx); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": err.Error()})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		m := metrics{UptimeSeconds: time.Since(o.Started).Seconds()}
		if o.Stats != nil {
			m.Capture = o.Stats.Stats()
		}
		if o.Shadow != nil {
			rep := o.Shadow.Report(o.ShadowMeta)
			m.Shadow = &rep
		}
		writeJSON(w, http.StatusOK, m)
	})
	return mux
}
