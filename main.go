// Copyright (c) 2024 AccelByte Inc. All Rights Reserved.
// This is licensed software from AccelByte Inc, for limitations
// and restrictions contact your company contract manager.

package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"session-dsm-grpc-plugin/pkg/client/ams"
	"session-dsm-grpc-plugin/pkg/client/awsgamelift"
	"session-dsm-grpc-plugin/pkg/client/gcpvm"
	"session-dsm-grpc-plugin/pkg/common"
	"session-dsm-grpc-plugin/pkg/config"
	"session-dsm-grpc-plugin/pkg/observability"
	sessiondsm "session-dsm-grpc-plugin/pkg/pb"
	serverAMS "session-dsm-grpc-plugin/pkg/server/ams"
	serverDemo "session-dsm-grpc-plugin/pkg/server/demo"
	serverGamelift "session-dsm-grpc-plugin/pkg/server/gamelift"
	serverGCP "session-dsm-grpc-plugin/pkg/server/gcpvm"

	"github.com/AccelByte/accelbyte-go-sdk/services-api/pkg/factory"
	"github.com/AccelByte/accelbyte-go-sdk/services-api/pkg/repository"
	"github.com/AccelByte/accelbyte-go-sdk/services-api/pkg/service/iam"
	"github.com/AccelByte/accelbyte-go-sdk/services-api/pkg/service/session"
	sdkAuth "github.com/AccelByte/accelbyte-go-sdk/services-api/pkg/utils/auth"
	"github.com/caarlos0/env"
	promgrpc "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/logging"
	"github.com/prometheus/client_golang/prometheus"
	prometheusCollectors "github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/filters"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
)

const (
	environment     = "production"
	metricsEndpoint = "/metrics"
	metricsPort     = 8080
	grpcPort        = 6565
)

var (
	serviceName = "extend-app-session-dsm"
	appVersion  = common.GetEnv("APP_VERSION", "dev")
	logLevelStr = common.GetEnv("LOG_LEVEL", "info")
	logFormat   = common.GetEnv("LOG_FORMAT", "json")
)

func main() {
	go func() {
		runtime.SetBlockProfileRate(1)
		runtime.SetMutexProfileFraction(10)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := observability.InitLogging(logFormat, logLevelStr)

	logger.Info("starting app server..")

	loggingOptions := []logging.Option{
		logging.WithLogOnEvents(logging.StartCall, logging.FinishCall),
		logging.WithLevels(logging.DefaultClientCodeToLevel),
		logging.WithDurationField(logging.DurationToDurationField),
	}

	srvMetrics := promgrpc.NewServerMetrics()
	unaryServerInterceptors := []grpc.UnaryServerInterceptor{
		srvMetrics.UnaryServerInterceptor(),
		logging.UnaryServerInterceptor(common.InterceptorLogger(logger), loggingOptions...),
	}
	streamServerInterceptors := []grpc.StreamServerInterceptor{
		srvMetrics.StreamServerInterceptor(),
		logging.StreamServerInterceptor(common.InterceptorLogger(logger), loggingOptions...),
	}

	// Set up tracing. Observability never blocks boot: InitTracing starts the app normally with
	// tracing disabled when no OTLP endpoint is configured.
	// service.name is OTEL_SERVICE_NAME verbatim, so every language reports the same name for the
	// same app. The Extend platform sets it to the app name.
	if val := common.GetEnv("OTEL_SERVICE_NAME", ""); val != "" {
		serviceName = val
	}
	shutdownTracing, err := observability.InitTracing(ctx, serviceName, appVersion, observability.AppTypeFunctionOverride, common.GetEnv("AB_NAMESPACE", "accelbyte"))
	if err != nil {
		logger.WarnContext(ctx, "tracing disabled", slog.String("error", err.Error()))
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(shutdownCtx); err != nil {
			logger.WarnContext(shutdownCtx, "tracing shutdown failed", slog.String("error", err.Error()))
		}
	}()

	// Trace every outgoing HTTP call globally, including AGS SDK calls.
	http.DefaultTransport = observability.NewTracingRoundTripper()

	// Preparing the IAM authorization
	var tokenRepo repository.TokenRepository = sdkAuth.DefaultTokenRepositoryImpl()
	var configRepo repository.ConfigRepository = sdkAuth.DefaultConfigRepositoryImpl()
	var refreshRepo repository.RefreshTokenRepository = &sdkAuth.RefreshTokenImpl{RefreshRate: 0.8, AutoRefresh: true}

	oauthService := iam.OAuth20Service{
		Client:                 factory.NewIamClient(configRepo),
		TokenRepository:        tokenRepo,
		RefreshTokenRepository: refreshRepo,
		ConfigRepository:       configRepo,
	}

	gameSessionService := session.GameSessionService{
		Client:           factory.NewSessionClient(configRepo),
		TokenRepository:  tokenRepo,
		ConfigRepository: configRepo,
	}

	if strings.ToLower(common.GetEnv("PLUGIN_GRPC_SERVER_AUTH_ENABLED", "true")) == "true" {
		refreshInterval := common.GetEnvInt("REFRESH_INTERVAL", 600)
		common.Validator = common.NewTokenValidator(oauthService, time.Duration(refreshInterval)*time.Second, true)
		err := common.Validator.Initialize(ctx)
		if err != nil {
			logger.Info(err.Error())
		}

		unaryServerInterceptors = append(unaryServerInterceptors, common.UnaryAuthServerIntercept)
		streamServerInterceptors = append(streamServerInterceptors, common.StreamAuthServerIntercept)
		logger.Info("added auth interceptors")
	}

	cfg := &config.Config{}

	flag.Usage = func() {
		flag.CommandLine.SetOutput(os.Stdout)
		for _, val := range cfg.HelpDocs() {
			//nolint:forbidigo
			fmt.Println(val)
		}

		//nolint:forbidigo
		fmt.Println("")
		flag.PrintDefaults()
	}
	flag.Parse()

	err = env.Parse(cfg)
	if err != nil {
		logger.Error("unable to parse environment variables", "error", err)

		return
	}

	grpcServer := grpc.NewServer(
		// Health checks and reflection are not traced: infrastructure and tools call them constantly,
		// and they say nothing about the requests the app serves.
		grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithFilter(filters.None(
			filters.HealthCheck(),
			filters.ServicePrefix("grpc.reflection."),
		)))),
		grpc.ChainUnaryInterceptor(unaryServerInterceptors...),
		grpc.ChainStreamInterceptor(streamServerInterceptors...),
	)

	logger.Info("Session Dsms Grpc Plugin", "provider", cfg.DsProvider)
	switch cfg.DsProvider {
	case "GAMELIFT":
		clientGamelift := awsgamelift.New(nil, cfg.GameliftRegion, &oauthService, &gameSessionService)
		dsmServiceGamelift := &serverGamelift.SessionDSM{
			UnimplementedSessionDsmServer: sessiondsm.UnimplementedSessionDsmServer{},
			ClientGamelift:                clientGamelift,
		}

		sessiondsm.RegisterSessionDsmServer(grpcServer, dsmServiceGamelift)

	case "GCP":
		clientGCPVM := gcpvm.New(cfg, &gameSessionService, &oauthService)
		dsmServiceGCP := &serverGCP.SessionDSM{
			UnimplementedSessionDsmServer: sessiondsm.UnimplementedSessionDsmServer{},
			ClientGCP:                     clientGCPVM,
		}

		sessiondsm.RegisterSessionDsmServer(grpcServer, dsmServiceGCP)

	case "AMS":
		amsClient := ams.New(
			cfg.ABBaseURL,
			func() string {
				token, errGetToken := oauthService.GetToken()
				if errGetToken != nil {
					logger.Error("failed to retrieve IAM token for AMS", "error", errGetToken)
					return ""
				}
				return token
			},
			cfg.AMSReqTimeout,
		)
		amsServer := &serverAMS.SessionDSM{
			AMSClient:     amsClient,
			SessionClient: &gameSessionService,
		}
		sessiondsm.RegisterSessionDsmServer(grpcServer, amsServer)

	default:

		dsmServiceDemo := &serverDemo.SessionDSM{
			SessionClient:                 &gameSessionService,
			IamClient:                     &oauthService,
			UnimplementedSessionDsmServer: sessiondsm.UnimplementedSessionDsmServer{},
		}

		sessiondsm.RegisterSessionDsmServer(grpcServer, dsmServiceDemo)
	}

	// Enable gRPC Reflection
	reflection.Register(grpcServer)
	logger.Info("gRPC reflection enabled")

	// Enable gRPC health check
	grpc_health_v1.RegisterHealthServer(grpcServer, health.NewServer())

	// Register Prometheus Metrics
	srvMetrics.InitializeMetrics(grpcServer)
	prometheusRegistry := prometheus.NewRegistry()
	prometheusRegistry.MustRegister(
		prometheusCollectors.NewGoCollector(),
		prometheusCollectors.NewProcessCollector(prometheusCollectors.ProcessCollectorOpts{}),
		srvMetrics,
	)

	go func() {
		http.Handle(metricsEndpoint, promhttp.HandlerFor(prometheusRegistry, promhttp.HandlerOpts{}))
		log.Fatal(http.ListenAndServe(fmt.Sprintf(":%d", metricsPort), nil))
	}()
	logger.Info("serving prometheus metrics", "port", metricsPort, "endpoint", metricsEndpoint)

	// Start gRPC Server
	logger.Info("starting gRPC server..")
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", grpcPort))
	if err != nil {
		logger.Error("failed to listen to tcp", "port", grpcPort, "error", err)
		os.Exit(1)
	}
	go func() {
		if err = grpcServer.Serve(lis); err != nil {
			logger.Error("failed to run gRPC server", "error", err)
			os.Exit(1)
		}
	}()
	logger.Info("gRPC server started")
	logger.Info("app server started")

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	logger.Info("signal received")
}
