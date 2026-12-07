package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	_ "net/http/pprof" //nolint:gosec // G108: pprof is served on a separate listener (:6061), gated by PPROF_ENABLED
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	sentry "github.com/getsentry/sentry-go"
	"github.com/go-chi/chi/v5"
	chiware "github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/diode"
	"github.com/rs/zerolog/hlog"
	"github.com/rs/zerolog/log"

	"github.com/brave/go-sync/cache"
	"github.com/brave/go-sync/command"
	"github.com/brave/go-sync/controller"
	"github.com/brave/go-sync/datastore"
	"github.com/brave/go-sync/middleware"
	syncContext "github.com/brave/go-sync/synccontext"
)

var (
	commit            string
	version           string
	buildTime         string
	healthCheckActive = true

	droppedLogTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "dropped_log_events_total",
		Help: "A counter for the number of dropped log messages",
	})
)

type baseCtxFunc = func(net.Listener) context.Context

type healthCheckData struct {
	BuildTime string `json:"buildTime"`
	Commit    string `json:"commit"`
	Version   string `json:"version"`
}

type healthCheckResponse struct {
	Data healthCheckData `json:"data"`
}

func setupLogger(ctx context.Context) (context.Context, *zerolog.Logger) {
	var output io.Writer = zerolog.ConsoleWriter{Out: os.Stdout}
	if os.Getenv("ENV") != "local" {
		// The diode writer drops log messages instead of blocking requests when stdout is slow.
		output = diode.NewWriter(os.Stdout, 1000, 20*time.Millisecond, func(missed int) {
			droppedLogTotal.Add(float64(missed))
		})
	}
	lg := zerolog.New(output).With().Timestamp().Logger().Level(zerolog.WarnLevel)
	return lg.WithContext(ctx), &lg
}

func healthCheck(w http.ResponseWriter, _ *http.Request) {
	if !healthCheckActive {
		w.WriteHeader(http.StatusGone)
		return
	}
	rsp := healthCheckResponse{Data: healthCheckData{BuildTime: buildTime, Commit: commit, Version: version}}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(rsp); err != nil {
		log.Error().Err(err).Msg("Write health check response failed")
	}
}

func setupRouter(ctx context.Context, logger *zerolog.Logger) (context.Context, *chi.Mux) {
	command.LoadHighDeviceLimitClientIDsFromEnv()

	r := chi.NewRouter()

	r.Use(chiware.RequestID)
	r.Use(chiware.Heartbeat("/"))

	if logger != nil {
		// Also handles panic recovery
		r.Use(hlog.NewHandler(*logger))
		r.Use(hlog.UserAgentHandler("user_agent"))
		r.Use(hlog.RequestIDHandler("req_id", "Request-Id"))
		r.Use(middleware.RequestLogger)
	}

	r.Use(chiware.Timeout(60 * time.Second))
	r.Use(middleware.CommonResponseHeaders)

	db, err := datastore.NewDynamo()
	if err != nil {
		sentry.CaptureException(err)
		log.Panic().Err(err).Msg("Must be able to init datastore to start")
	}

	redis := cache.NewRedisClient()
	cache := cache.NewCache(cache.NewRedisClientWithPrometheus(redis, "redis"))

	// Provide datastore & cache via context
	ctx = context.WithValue(ctx, syncContext.ContextKeyDatastore, db)
	ctx = context.WithValue(ctx, syncContext.ContextKeyCache, &cache)

	r.Mount("/v2", controller.SyncRouter(
		cache,
		datastore.NewDatastoreWithPrometheus(db, "dynamo")))
	r.Get("/metrics", promhttp.Handler().ServeHTTP)

	log.Info().
		Str("version", version).
		Str("commit", commit).
		Str("buildTime", buildTime).
		Msg("server starting up")

	r.Get("/health-check", healthCheck)
	return ctx, r
}

func setupBaseCtx(ctx context.Context) baseCtxFunc {
	return func(_ net.Listener) context.Context {
		return ctx
	}
}

// StartServer starts the sync proxy server on port 8295
func StartServer() {
	serverCtx, logger := setupLogger(context.Background())

	// Setup Sentry.
	sentryDsn := os.Getenv("SENTRY_DSN")
	if sentryDsn != "" {
		err := sentry.Init(sentry.ClientOptions{
			Dsn:     sentryDsn,
			Release: fmt.Sprintf("go-sync@%s-%s", commit, buildTime),
		})
		if err != nil {
			logger.Panic().Err(err).Msg("Init sentry failed")
		}
	}

	subLog := logger.Info().Str("prefix", "main")
	subLog.Msg("Starting server")

	serverCtx, r := setupRouter(serverCtx, logger)

	port := ":8295"
	srv := http.Server{
		Addr:              port,
		Handler:           r,
		BaseContext:       setupBaseCtx(serverCtx),
		ReadHeaderTimeout: 10 * time.Second,
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	go func() {
		<-sig
		log.Info().Msg("SIGTERM received, disabling health check")

		healthCheckActive = false // disable health check

		time.Sleep(60 * time.Second)
		if err := srv.Shutdown(serverCtx); err != nil {
			log.Err(err).Msg("HTTP server graceful shutdown failed")
		}
	}()

	// Add profiling flag to enable profiling routes.
	if on, _ := strconv.ParseBool(os.Getenv("PPROF_ENABLED")); on {
		// pprof attaches routes to default serve mux
		// host:6061/debug/pprof/
		go func() {
			//nolint:gosec // G114: pprof diagnostic server
			if err := http.ListenAndServe(":6061", http.DefaultServeMux); err != nil {
				log.Err(err).Msg("pprof service returned error")
			}
		}()
	}

	err := srv.ListenAndServe()
	//nolint:errorlint // Error during shutdown in signal handler is acceptable
	if err == http.ErrServerClosed {
		log.Info().Msg("HTTP server closed")
	} else if err != nil {
		sentry.CaptureException(err)
		log.Panic().Err(err).Msg("HTTP server start failed!")
	}
}
