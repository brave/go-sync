package middleware

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const handlerLabel = "handler"

var (
	inFlightGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "in_flight_requests",
		Help: "A gauge of requests currently being served by the wrapped handler.",
	})

	requestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "api_requests_total",
		Help: "Number of requests per handler.",
	}, []string{handlerLabel, "code", "method"})

	requestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "request_duration_seconds",
		Help:    "A histogram of latencies for requests.",
		Buckets: []float64{.25, .5, 1, 2.5, 5, 10},
	}, []string{handlerLabel, "method"})
)

// InstrumentHandler records request counts, latency and in-flight requests for
// h, labelled with name.
func InstrumentHandler(name string, h http.Handler) http.Handler {
	lbl := prometheus.Labels{handlerLabel: name}
	return promhttp.InstrumentHandlerInFlight(inFlightGauge,
		promhttp.InstrumentHandlerCounter(requestsTotal.MustCurryWith(lbl),
			promhttp.InstrumentHandlerDuration(requestDuration.MustCurryWith(lbl), h)),
	)
}
