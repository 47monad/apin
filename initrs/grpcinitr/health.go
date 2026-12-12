package grpcinitr

import (
	"context"
	"errors"
	"time"

	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
)

const healthCheckTimeout = 2 * time.Second

// RunHealthCheck keeps the standard gRPC health status of service in step
// with checker and returns nil when ctx is cancelled.
//
// Startup contract: after argument validation, service is published as
// NOT_SERVING synchronously, before RunHealthCheck probes anything, so the
// name is never NOT_FOUND while the first probe is pending or when a
// dependency is unreachable. The first probe then runs immediately (not after
// interval), and its result is published. Afterwards the checker runs every
// interval and the status is only updated when the result changes. Each probe
// gets a 2s timeout derived from ctx; the checker should honor its context.
//
// If ctx is already cancelled on entry, RunHealthCheck returns nil without
// publishing or probing, since the server is shutting down. A probe that
// finishes after ctx was cancelled is discarded.
//
// Two modes. With a non-empty service, only that name is managed and the
// empty name ("") keeps the standard health server's default of SERVING. With
// service == "", the checker drives the overall server status: it becomes
// NOT_SERVING at entry until the first probe passes, and NOT_SERVING whenever
// the checker fails.
//
// Calling RunHealthCheck again for the same name (for example a runner
// restart) resets it to NOT_SERVING until that call's first probe passes. The
// NOT_SERVING guarantee starts once the function has been entered: a Check
// that races ahead of the goroutine's start can still see NOT_FOUND for a
// named service, or the default SERVING when service == "".
func (shell *ServerShell) RunHealthCheck(ctx context.Context, service string, interval time.Duration, checker func(context.Context) bool) error {
	if shell == nil || shell.HealthServer == nil {
		return errors.New("grpcinitr: health checking is not enabled")
	}
	if interval <= 0 {
		return errors.New("grpcinitr: health check interval must be positive")
	}
	if checker == nil {
		return errors.New("grpcinitr: health checker is nil")
	}
	if ctx.Err() != nil {
		return nil
	}

	serving := false
	shell.HealthServer.SetServingStatus(service, healthgrpc.HealthCheckResponse_NOT_SERVING)

	// probe runs one check and reports whether ctx was cancelled meanwhile.
	probe := func() (cancelled bool) {
		checkCtx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
		isServing := checker(checkCtx)
		cancel()
		if ctx.Err() != nil {
			return true
		}
		if isServing != serving {
			status := healthgrpc.HealthCheckResponse_NOT_SERVING
			if isServing {
				status = healthgrpc.HealthCheckResponse_SERVING
			}
			shell.HealthServer.SetServingStatus(service, status)
			serving = isServing
		}
		return false
	}

	if probe() {
		return nil
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if probe() {
				return nil
			}
		}
	}
}
