package server

var (
	SetupLogger = setupLogger
	SetupRouter = setupRouter
)

func SetHealthCheckActive(active bool) {
	healthCheckActive = active
}
