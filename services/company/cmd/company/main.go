package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sk1fy/team-os-backend/services/company/internal/taskcontrolbridge"

	"github.com/jackc/pgx/v5/pgxpool"
	companyv1 "github.com/sk1fy/team-os-backend/contracts/gen/go/company/v1"
	sharedauth "github.com/sk1fy/team-os-backend/pkg/auth"
	"github.com/sk1fy/team-os-backend/pkg/buildinfo"
	"github.com/sk1fy/team-os-backend/pkg/eventbus"
	"github.com/sk1fy/team-os-backend/pkg/httpx"
	"github.com/sk1fy/team-os-backend/services/company/internal/activitybridge"
	"github.com/sk1fy/team-os-backend/services/company/internal/application"
	"github.com/sk1fy/team-os-backend/services/company/internal/companyentrybridge"
	"github.com/sk1fy/team-os-backend/services/company/internal/config"
	"github.com/sk1fy/team-os-backend/services/company/internal/consumers"
	"github.com/sk1fy/team-os-backend/services/company/internal/corebridge"
	"github.com/sk1fy/team-os-backend/services/company/internal/externalusers"
	"github.com/sk1fy/team-os-backend/services/company/internal/outbox"
	"github.com/sk1fy/team-os-backend/services/company/internal/storage/db"
	"github.com/sk1fy/team-os-backend/services/company/internal/transport/distributionhttp"
	companygrpc "github.com/sk1fy/team-os-backend/services/company/internal/transport/grpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	grpc_health_v1 "google.golang.org/grpc/health/grpc_health_v1"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Printf("company revision=%s\n", buildinfo.Revision)
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "healthcheck" {
		if err := healthcheck(os.Args[2]); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("company stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	configuration, err := config.Load()
	if err != nil {
		return err
	}
	shutdownTelemetry, err := httpx.SetupTelemetry("company")
	if err != nil {
		return fmt.Errorf("настроить телеметрию: %w", err)
	}
	defer func() {
		if shutdownErr := shutdownTelemetry(); shutdownErr != nil {
			logger.Error("shutdown telemetry", "error", shutdownErr)
		}
	}()
	privateKey, err := sharedauth.ParsePrivateKey(configuration.JWTPrivateKey)
	if err != nil {
		return fmt.Errorf("COMPANY_JWT_PRIVATE_KEY: %w", err)
	}
	issuer := sharedauth.NewTokenIssuer(
		privateKey, configuration.JWTIssuer, configuration.JWTAudience, configuration.AccessTTL,
	)
	verifier := sharedauth.NewTokenVerifier(
		privateKey.Public().(ed25519.PublicKey),
		configuration.JWTIssuer,
		configuration.JWTAudience,
	)

	poolConfig, err := pgxpool.ParseConfig(configuration.DatabaseURL)
	if err != nil {
		return fmt.Errorf("parse COMPANY_DB_URL: %w", err)
	}
	poolConfig.MaxConns = 20
	poolConfig.MinConns = 2
	poolConfig.MaxConnLifetime = time.Hour
	pool, err := pgxpool.NewWithConfig(context.Background(), poolConfig)
	if err != nil {
		return fmt.Errorf("connect to PostgreSQL: %w", err)
	}
	defer pool.Close()
	startupContext, startupCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer startupCancel()
	if err = pool.Ping(startupContext); err != nil {
		return fmt.Errorf("ping PostgreSQL: %w", err)
	}
	bus, err := eventbus.Connect(configuration.NATSURL)
	if err != nil {
		return err
	}
	defer func() {
		if drainErr := bus.Drain(); drainErr != nil {
			logger.Error("NATS drain failed", "error", drainErr)
		}
	}()
	serviceOptions := []application.ServiceOption{
		application.WithAmoSyncInterval(configuration.AmoSyncInterval),
		application.WithCompanyRegistrationTTL(configuration.RegistrationTokenTTL),
		application.WithAmoWidgetSessionTTL(configuration.AmoWidgetSessionTTL),
		application.WithLogger(logger),
	}
	if configuration.CompanyEntrySubjectCheckURL != "" {
		checker, e := companyentrybridge.New(configuration.CompanyEntrySubjectCheckURL, configuration.CompanyEntrySubjectCheckKey)
		if e != nil {
			return e
		}
		serviceOptions = append(serviceOptions, application.WithAmoEntrySubjectChecker(checker))
	}
	if configuration.ActivityCoreURL != "" || configuration.ActivityManagementToken != "" || configuration.ActivityBindings != "" {
		client, e := activitybridge.New(configuration.ActivityCoreURL, configuration.ActivityManagementToken)
		if e != nil {
			logger.Error("invalid Activity configuration")
			os.Exit(1)
		}
		bindings, e := activitybridge.ParseBindings(configuration.ActivityBindings)
		if e != nil {
			logger.Error("invalid Activity bindings")
			os.Exit(1)
		}
		serviceOptions = append(serviceOptions, application.WithActivity(client, bindings))
	}
	if configuration.TaskControlCoreURL != "" {
		client, e := taskcontrolbridge.New(configuration.TaskControlCoreURL, configuration.TaskControlKeyID, configuration.TaskControlSecret)
		if e != nil {
			return e
		}
		keys := map[string]ed25519.PublicKey{}
		for id, raw := range configuration.TaskControlAssertionKeys {
			key, e := base64.StdEncoding.DecodeString(raw)
			if e != nil {
				return e
			}
			keys[id] = ed25519.PublicKey(key)
		}
		serviceOptions = append(serviceOptions, application.WithTaskControl(client, keys))
	}
	if configuration.DistributionCoreURL != "" {
		client, e := corebridge.New(configuration.DistributionCoreURL, configuration.DistributionKeyID, configuration.DistributionKeys[configuration.DistributionKeyID])
		if e != nil {
			return e
		}
		serviceOptions = append(serviceOptions, application.WithDistributionCore(client), application.WithDistributionDeliveryCore(client))
	}
	if configuration.AmoImportEnabled {
		externalUsersClient, externalClientErr := externalusers.NewClient(externalusers.Config{
			APIURL: configuration.ExternalAPIURL, AppName: configuration.AmoAppName,
			Timeout: configuration.ExternalTimeout,
		})
		if externalClientErr != nil {
			return fmt.Errorf("initialize amoCRM employees client: %w", externalClientErr)
		}
		serviceOptions = append(serviceOptions, application.WithExternalEmployeeProvider(externalUsersClient))
	}
	service, err := application.NewService(pool, issuer, serviceOptions...)
	if err != nil {
		return fmt.Errorf("initialize company application: %w", err)
	}

	consumerContext, consumerCancel := context.WithCancel(context.Background())
	defer consumerCancel()
	go service.RunDistributionQueueExpiry(consumerContext)
	go service.RunTaskControlRuntimeCleanup(consumerContext)
	go service.RunTaskControlResolver(consumerContext)
	go func() {
		if err := service.RunTaskControlReferences(consumerContext); err != nil && consumerContext.Err() == nil {
			logger.Error("task control reference worker failed", "error", err)
		}
	}()
	if configuration.DistributionCoreURL != "" {
		go service.RunDistributionDelivery(consumerContext)
	}
	if err = consumers.Start(consumerContext, bus, pool, logger); err != nil {
		return fmt.Errorf("start academy consumers: %w", err)
	}

	var listenConfig net.ListenConfig
	grpcListener, err := listenConfig.Listen(context.Background(), "tcp", configuration.GRPCAddr)
	if err != nil {
		return fmt.Errorf("listen gRPC: %w", err)
	}
	grpcServer := grpc.NewServer(
		grpc.ChainUnaryInterceptor(httpx.LogRPCErrors(logger)),
		grpc.MaxRecvMsgSize(2<<20),
		grpc.MaxSendMsgSize(8<<20),
	)
	companyv1.RegisterCompanyServiceServer(
		grpcServer,
		companygrpc.NewServer(service, verifier, configuration.GatewayServiceToken).WithTasksServiceToken(configuration.TasksServiceToken),
	)
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(grpcServer, healthServer)

	httpRouter := http.NewServeMux()
	if len(configuration.DistributionKeys) > 0 {
		callbacks := &distributionhttp.Handler{Keys: configuration.DistributionKeys, Store: db.New(pool), Service: service}
		httpRouter.Handle("POST /internal/v1/schedule/{operation}", callbacks)
		httpRouter.Handle("POST /internal/v1/distribution/widget-setup", callbacks)
		httpRouter.Handle("POST /internal/v1/distribution/widget-runtime", callbacks)
		httpRouter.Handle("POST /internal/v1/distribution/widget-access", callbacks)
		httpRouter.Handle("POST /internal/v1/distribution/validate-decision", callbacks)
		httpRouter.Handle("POST /internal/v1/distribution/events", callbacks)
		httpRouter.Handle("POST /internal/v1/distribution/results", callbacks)
	}
	httpRouter.Handle("GET /metrics", httpx.MetricsHandler())
	httpRouter.Handle("GET /readyz", httpx.Readyz(map[string]httpx.ReadinessCheck{
		"postgres": func(ctx context.Context) error {
			checkContext, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			return pool.Ping(checkContext)
		},
		"nats": func(ctx context.Context) error {
			checkContext, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			return bus.Ready(checkContext)
		},
	}))
	httpServer := &http.Server{
		Addr: configuration.HTTPAddr,
		Handler: httpx.Chain(
			httpRouter,
			httpx.RequestID,
			httpx.Recoverer(logger),
			httpx.Tracing("company"),
			httpx.Metrics,
			httpx.Logging(logger),
		),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	rootContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runCompanyRegistrationCleanup(rootContext, service, logger)
	serverErrors := make(chan error, 3)
	go func() {
		logger.Info("company gRPC server started", "address", configuration.GRPCAddr)
		serverErrors <- grpcServer.Serve(grpcListener)
	}()
	go func() {
		logger.Info("company HTTP server started", "address", configuration.HTTPAddr)
		serverErrors <- httpServer.ListenAndServe()
	}()
	go func() {
		serverErrors <- outbox.NewRelay(pool, bus, logger).Run(rootContext)
	}()

	signalContext, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var runErr error
	select {
	case <-signalContext.Done():
	case runErr = <-serverErrors:
		if errors.Is(runErr, http.ErrServerClosed) || errors.Is(runErr, grpc.ErrServerStopped) {
			runErr = nil
		}
	}
	cancel()
	healthServer.SetServingStatus("", grpc_health_v1.HealthCheckResponse_NOT_SERVING)
	shutdownContext, shutdownCancel := context.WithTimeout(context.Background(), configuration.ShutdownTimeout)
	defer shutdownCancel()
	if err = httpServer.Shutdown(shutdownContext); err != nil && runErr == nil {
		runErr = fmt.Errorf("shutdown HTTP: %w", err)
	}
	grpcStopped := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(grpcStopped)
	}()
	select {
	case <-grpcStopped:
	case <-shutdownContext.Done():
		grpcServer.Stop()
		if runErr == nil {
			runErr = errors.New("gRPC graceful shutdown timed out")
		}
	}
	return runErr
}

func runCompanyRegistrationCleanup(ctx context.Context, service *application.Service, logger *slog.Logger) {
	const tokenRetention = 7 * 24 * time.Hour
	cleanup := func() {
		if err := service.CleanupDistributionServiceNonces(ctx); err != nil {
			logger.Error("distribution nonce cleanup failed", "error", err)
		}
		cleanupContext, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		deleted, err := service.CleanupCompanyRegistrationTokens(cleanupContext, tokenRetention)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				logger.Error("company registration token cleanup failed", "error", err)
			}
			return
		}
		continuations, err := service.CleanupAmoWidgetContinuations(
			cleanupContext, time.Now().UTC().Add(-tokenRetention),
		)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				logger.Error("amoCRM widget continuation cleanup failed", "error", err)
			}
			return
		}
		logger.Info("company registration token cleanup completed",
			"company_registration_tokens", deleted,
			"amo_widget_continuations", continuations,
		)
	}
	cleanup()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cleanup()
		}
	}
}

func healthcheck(url string) error {
	client := &http.Client{Timeout: 2 * time.Second}
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("healthcheck returned %s", response.Status)
	}
	return nil
}
