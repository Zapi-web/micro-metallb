package server

import (
	"context"
	"net/http"
)

type API struct {
	readinessProbe ReadinessProbe
	metricsHandler http.Handler
}

//go:generate mockery --name ReadinessProbe
type ReadinessProbe interface {
	Ping(ctx context.Context) error
}

func NewAPI(probe ReadinessProbe, metricsHandler http.Handler) *API {
	return &API{
		readinessProbe: probe,
		metricsHandler: metricsHandler,
	}
}

func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", a.HandleHealthz)
	mux.HandleFunc("GET /readyz", a.HandleReadyz)
	mux.Handle("GET /metrics", a.metricsHandler)

	return mux
}
