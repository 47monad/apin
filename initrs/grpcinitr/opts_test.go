package grpcinitr_test

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/47monad/apin/initrs/grpcinitr"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestConfigAndOptionsControlFeatures(t *testing.T) {
	configured, err := grpcinitr.New(t.Context(), grpcinitr.WithConfig(&grpcinitr.ServerConfig{
		Reflection:  true,
		HealthCheck: true,
	}))
	require.NoError(t, err)
	services := configured.Server.GetServiceInfo()
	require.Contains(t, services, "grpc.health.v1.Health")
	require.Contains(t, services, "grpc.reflection.v1.ServerReflection")

	overridden, err := grpcinitr.New(t.Context(),
		grpcinitr.WithConfig(&grpcinitr.ServerConfig{Reflection: true, HealthCheck: true}),
		grpcinitr.WithReflection(false),
		grpcinitr.WithHealthCheck(false),
	)
	require.NoError(t, err)
	services = overridden.Server.GetServiceInfo()
	require.NotContains(t, services, "grpc.health.v1.Health")
	require.NotContains(t, services, "grpc.reflection.v1.ServerReflection")

	optionOnly, err := grpcinitr.New(t.Context(), grpcinitr.WithReflection(true))
	require.NoError(t, err)
	require.Contains(t, optionOnly.Server.GetServiceInfo(), "grpc.reflection.v1.ServerReflection")
}

func TestNamedConfigCreatesIndependentlyManagedServersAndClients(t *testing.T) {
	config := grpcinitr.Config{
		Servers: map[string]grpcinitr.ServerConfig{
			"public": {Reflection: true, Port: 50051},
			"admin":  {HealthCheck: true, Port: 50052},
		},
		Clients: map[string]grpcinitr.ClientConfig{
			"billing": {Target: "passthrough:///billing"},
			"orders":  {Target: "passthrough:///orders"},
		},
	}

	public, err := grpcinitr.NewServer(t.Context(), config.Servers["public"])
	require.NoError(t, err)
	admin, err := grpcinitr.NewServer(t.Context(), config.Servers["admin"])
	require.NoError(t, err)
	billing, err := grpcinitr.NewClient(t.Context(), config.Clients["billing"],
		grpcinitr.WithDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())),
	)
	require.NoError(t, err)
	orders, err := grpcinitr.NewClient(t.Context(), config.Clients["orders"],
		grpcinitr.WithDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())),
	)
	require.NoError(t, err)

	require.NotSame(t, public, admin)
	require.Contains(t, public.Server.GetServiceInfo(), "grpc.reflection.v1.ServerReflection")
	require.NotContains(t, public.Server.GetServiceInfo(), "grpc.health.v1.Health")
	require.Contains(t, admin.Server.GetServiceInfo(), "grpc.health.v1.Health")
	require.NotContains(t, admin.Server.GetServiceInfo(), "grpc.reflection.v1.ServerReflection")
	require.Equal(t, 50051, public.Port)
	require.Equal(t, 50052, admin.Port)
	require.NotNil(t, billing.Conn)
	require.NotNil(t, orders.Conn)

	require.NoError(t, public.Close(t.Context()))
	require.NoError(t, billing.Close(t.Context()))
	require.Equal(t, "SHUTDOWN", billing.Conn.GetState().String())
	require.NotEqual(t, "SHUTDOWN", orders.Conn.GetState().String())
	require.NoError(t, admin.Close(t.Context()))
	require.NoError(t, orders.Close(t.Context()))
	require.Equal(t, "SHUTDOWN", orders.Conn.GetState().String())
}

func TestNamedServerConfigValidation(t *testing.T) {
	_, err := grpcinitr.NewServer(t.Context(), grpcinitr.ServerConfig{Port: 65536})
	require.ErrorContains(t, err, "grpcinitr: port must be between 1 and 65535")
	_, err = grpcinitr.NewClient(t.Context(), grpcinitr.ClientConfig{})
	require.ErrorContains(t, err, "grpcinitr: client target is required")
}

func TestServerOptionsAndInterceptorsRemainAvailable(t *testing.T) {
	interceptorCalled := false
	nativeOption := grpc.UnknownServiceHandler(func(_ any, _ grpc.ServerStream) error {
		return status.Error(codes.Unimplemented, "native server option reached")
	})
	shell, err := grpcinitr.New(t.Context(),
		grpcinitr.WithServerOptions(nativeOption),
		grpcinitr.WithHealthCheck(true),
		grpcinitr.WithInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			interceptorCalled = true
			return handler(ctx, req)
		}),
	)
	require.NoError(t, err)
	defer func() { _ = shell.Close(t.Context()) }()

	listener := bufconn.Listen(1024 * 1024)
	defer func() { _ = listener.Close() }()
	go func() { _ = shell.Server.Serve(listener) }()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	_, err = grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	require.NoError(t, err)
	require.True(t, interceptorCalled)

	err = conn.Invoke(ctx, "/unknown.Service/Method", &emptypb.Empty{}, &emptypb.Empty{})
	require.Error(t, err)
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.True(t, strings.Contains(err.Error(), "native server option reached"))
}

func TestStreamInterceptorRemainsAvailable(t *testing.T) {
	streamInterceptorCalled := false
	shell, err := grpcinitr.New(t.Context(),
		grpcinitr.WithHealthCheck(true),
		grpcinitr.WithStreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			streamInterceptorCalled = true
			return handler(srv, stream)
		}),
	)
	require.NoError(t, err)
	defer func() { _ = shell.Close(t.Context()) }()

	listener := bufconn.Listen(1024 * 1024)
	defer func() { _ = listener.Close() }()
	go func() { _ = shell.Server.Serve(listener) }()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	stream, err := grpc_health_v1.NewHealthClient(conn).Watch(ctx, &grpc_health_v1.HealthCheckRequest{Service: "api"})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.NoError(t, err)
	require.True(t, streamInterceptorCalled)
}

func TestRunHealthCheckUpdatesHealthServiceAndStopsOnContext(t *testing.T) {
	shell, err := grpcinitr.New(t.Context(), grpcinitr.WithHealthCheck(true))
	require.NoError(t, err)
	defer func() { _ = shell.Close(t.Context()) }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checked := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- shell.RunHealthCheck(ctx, "api", time.Millisecond, func(context.Context) bool {
			select {
			case checked <- struct{}{}:
			default:
			}
			return false
		})
	}()

	select {
	case <-checked:
	case <-time.After(time.Second):
		t.Fatal("health checker was not called")
	}
	// Publication happens after the checker returns, so wait for it.
	requireHealthStatus(t, shell, "api", grpc_health_v1.HealthCheckResponse_NOT_SERVING)

	cancel()
	require.NoError(t, <-done)
}

func TestRunHealthCheckPublishesFirstResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		check  bool
		status grpc_health_v1.HealthCheckResponse_ServingStatus
	}{
		{name: "serving", check: true, status: grpc_health_v1.HealthCheckResponse_SERVING},
		{name: "not serving", check: false, status: grpc_health_v1.HealthCheckResponse_NOT_SERVING},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shell, err := grpcinitr.New(t.Context(), grpcinitr.WithHealthCheck(true))
			require.NoError(t, err)
			defer func() { _ = shell.Close(t.Context()) }()

			// Before the checker runs, the named service is not registered.
			_, err = shell.HealthServer.Check(t.Context(), &grpc_health_v1.HealthCheckRequest{Service: "api"})
			require.Error(t, err)
			require.Equal(t, codes.NotFound, status.Code(err))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			checked := make(chan struct{}, 1)
			done := make(chan error, 1)
			go func() {
				done <- shell.RunHealthCheck(ctx, "api", time.Millisecond, func(context.Context) bool {
					select {
					case checked <- struct{}{}:
					default:
					}
					return tc.check
				})
			}()

			select {
			case <-checked:
			case <-time.After(time.Second):
				t.Fatal("health checker was not called")
			}

			// The first result must be published even when it matches the
			// optimistic default, rather than leaving SERVICE_UNKNOWN.
			require.Eventually(t, func() bool {
				response, err := shell.HealthServer.Check(context.Background(), &grpc_health_v1.HealthCheckRequest{Service: "api"})
				return err == nil && response.Status == tc.status
			}, time.Second, 10*time.Millisecond, "first result %v was not published", tc.check)

			cancel()
			require.NoError(t, <-done)
		})
	}
}

func TestRunHealthCheckReturnsWithoutProbingWhenCancelledAtEntry(t *testing.T) {
	shell, err := grpcinitr.New(t.Context(), grpcinitr.WithHealthCheck(true))
	require.NoError(t, err)
	defer func() { _ = shell.Close(t.Context()) }()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	called := make(chan struct{}, 1)
	require.NoError(t, shell.RunHealthCheck(ctx, "api", time.Hour, func(context.Context) bool {
		called <- struct{}{}
		return true
	}))

	select {
	case <-called:
		t.Fatal("checker ran after cancellation")
	default:
	}
	// An already-cancelled context publishes nothing.
	_, err = shell.HealthServer.Check(t.Context(), &grpc_health_v1.HealthCheckRequest{Service: "api"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

func healthStatus(shell *grpcinitr.ServerShell, service string) (grpc_health_v1.HealthCheckResponse_ServingStatus, error) {
	response, err := shell.HealthServer.Check(context.Background(), &grpc_health_v1.HealthCheckRequest{Service: service})
	if err != nil {
		return grpc_health_v1.HealthCheckResponse_UNKNOWN, err
	}
	return response.Status, nil
}

func requireHealthStatus(t *testing.T, shell *grpcinitr.ServerShell, service string, want grpc_health_v1.HealthCheckResponse_ServingStatus) {
	t.Helper()
	require.Eventually(t, func() bool {
		got, err := healthStatus(shell, service)
		return err == nil && got == want
	}, 2*time.Second, time.Millisecond, "service %q did not reach %v", service, want)
}

func TestRunHealthCheckFirstProbeDoesNotWaitForTick(t *testing.T) {
	for _, tc := range []struct {
		name   string
		check  bool
		status grpc_health_v1.HealthCheckResponse_ServingStatus
	}{
		{name: "healthy", check: true, status: grpc_health_v1.HealthCheckResponse_SERVING},
		{name: "unhealthy", check: false, status: grpc_health_v1.HealthCheckResponse_NOT_SERVING},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shell, err := grpcinitr.New(t.Context(), grpcinitr.WithHealthCheck(true))
			require.NoError(t, err)
			defer func() { _ = shell.Close(t.Context()) }()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			called := make(chan struct{}, 1)
			done := make(chan error, 1)
			go func() {
				done <- shell.RunHealthCheck(ctx, "api", time.Hour, func(context.Context) bool {
					select {
					case called <- struct{}{}:
					default:
					}
					return tc.check
				})
			}()

			// With a 1h interval, only the immediate first probe can call this.
			select {
			case <-called:
			case <-time.After(2 * time.Second):
				t.Fatal("first probe did not run before the first tick")
			}
			requireHealthStatus(t, shell, "api", tc.status)
			// Liveness for "" is never changed.
			requireHealthStatus(t, shell, "", grpc_health_v1.HealthCheckResponse_SERVING)

			cancel()
			require.NoError(t, <-done)
		})
	}
}

func TestRunHealthCheckReportsNotServingWhileFirstProbeBlocks(t *testing.T) {
	shell, err := grpcinitr.New(t.Context(), grpcinitr.WithHealthCheck(true))
	require.NoError(t, err)
	defer func() { _ = shell.Close(t.Context()) }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- shell.RunHealthCheck(ctx, "api", time.Hour, func(context.Context) bool {
			close(started)
			<-release
			return true
		})
	}()

	<-started
	got, err := healthStatus(shell, "api")
	require.NoError(t, err, "named service must not be NOT_FOUND while the first probe runs")
	require.Equal(t, grpc_health_v1.HealthCheckResponse_NOT_SERVING, got)
	got, err = healthStatus(shell, "")
	require.NoError(t, err)
	require.Equal(t, grpc_health_v1.HealthCheckResponse_SERVING, got)

	close(release)
	requireHealthStatus(t, shell, "api", grpc_health_v1.HealthCheckResponse_SERVING)
	requireHealthStatus(t, shell, "", grpc_health_v1.HealthCheckResponse_SERVING)

	cancel()
	require.NoError(t, <-done)
}

func TestRunHealthCheckCancelDuringFirstProbeDoesNotPublishResult(t *testing.T) {
	shell, err := grpcinitr.New(t.Context(), grpcinitr.WithHealthCheck(true))
	require.NoError(t, err)
	defer func() { _ = shell.Close(t.Context()) }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- shell.RunHealthCheck(ctx, "api", time.Hour, func(context.Context) bool {
			close(started)
			<-release
			return true
		})
	}()

	<-started
	cancel()
	close(release)
	require.NoError(t, <-done)

	got, err := healthStatus(shell, "api")
	require.NoError(t, err)
	require.Equal(t, grpc_health_v1.HealthCheckResponse_NOT_SERVING, got)
}

func TestServeReturnsOnContextAndCloseStopsNativeServer(t *testing.T) {
	shell, err := grpcinitr.New(t.Context(), grpcinitr.WithHealthCheck(true))
	require.NoError(t, err)

	listener := bufconn.Listen(1024 * 1024)
	ctx, cancel := context.WithCancel(t.Context())
	serveDone := make(chan error, 1)
	go func() { serveDone <- shell.Serve(ctx, listener) }()

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	checkCtx, checkCancel := context.WithTimeout(t.Context(), time.Second)
	defer checkCancel()
	_, err = grpc_health_v1.NewHealthClient(conn).Check(checkCtx, &grpc_health_v1.HealthCheckRequest{})
	require.NoError(t, err)

	cancel()
	require.NoError(t, <-serveDone)

	closeCtx, closeCancel := context.WithTimeout(t.Context(), time.Second)
	defer closeCancel()
	require.NoError(t, shell.Close(closeCtx))
	require.NoError(t, listener.Close())
}

func TestCloseUsesCallerDeadlineToForceStop(t *testing.T) {
	started := make(chan struct{})
	shell, err := grpcinitr.New(t.Context(), grpcinitr.WithServerOptions(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		close(started)
		<-stream.Context().Done()
		return stream.Context().Err()
	})))
	require.NoError(t, err)

	listener := bufconn.Listen(1024 * 1024)
	serveDone := make(chan error, 1)
	go func() { serveDone <- shell.Serve(t.Context(), listener) }()

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	invokeDone := make(chan error, 1)
	go func() {
		invokeDone <- conn.Invoke(context.Background(), "/unknown.Service/Method", &emptypb.Empty{}, &emptypb.Empty{})
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("request did not reach the blocking handler")
	}

	closeCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	err = shell.Close(closeCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, <-serveDone)
	require.NoError(t, listener.Close())
	select {
	case <-invokeDone:
	case <-time.After(time.Second):
		t.Fatal("forced stop did not unblock the active request")
	}
}

func TestRunHealthCheckEmptyNameDrivesOverallStatus(t *testing.T) {
	shell, err := grpcinitr.New(t.Context(), grpcinitr.WithHealthCheck(true))
	require.NoError(t, err)
	defer func() { _ = shell.Close(t.Context()) }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	var healthy atomic.Bool
	healthy.Store(true)
	var calls atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- shell.RunHealthCheck(ctx, "", 5*time.Millisecond, func(context.Context) bool {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			return healthy.Load()
		})
	}()

	<-started
	got, err := healthStatus(shell, "")
	require.NoError(t, err)
	require.Equal(t, grpc_health_v1.HealthCheckResponse_NOT_SERVING, got)

	close(release)
	requireHealthStatus(t, shell, "", grpc_health_v1.HealthCheckResponse_SERVING)

	healthy.Store(false)
	requireHealthStatus(t, shell, "", grpc_health_v1.HealthCheckResponse_NOT_SERVING)

	cancel()
	require.NoError(t, <-done)
}
