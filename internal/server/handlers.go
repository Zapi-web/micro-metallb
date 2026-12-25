package server

import (
	"log/slog"
	"net/http"
)

func (a *API) HandleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

func (a *API) HandleReadyz(w http.ResponseWriter, r *http.Request) {
	err := a.readinessProbe.Ping(r.Context())

	if err != nil {
		slog.Error("service is unavailable", "err", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}
