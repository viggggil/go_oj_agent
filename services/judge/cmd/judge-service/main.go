package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"time"

	kratos "github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-kratos/kratos/v3/registry"
	kgrpc "github.com/go-kratos/kratos/v3/transport/grpc"

	"github.com/viggggil/go_oj_agent/pkg/observability"
	"github.com/viggggil/go_oj_agent/services/judge/internal/conf"
	"github.com/viggggil/go_oj_agent/services/judge/internal/server"
)

type App = kratos.App

func main() {
	flagconf := flag.String("conf", "services/judge/configs/config.yaml", "config path")
	flag.Parse()

	logger := newJSONLogger(os.Stdout)
	errorLogger := newJSONLogger(os.Stderr)
	slog.SetDefault(logger)
	c := config.New(config.WithSource(file.NewSource(*flagconf), env.NewSource("KRATOS")))
	if err := c.Load(); err != nil {
		errorLogger.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	var bc conf.Bootstrap
	if err := c.Scan(&bc); err != nil {
		errorLogger.Error("failed to scan config", "error", err)
		os.Exit(1)
	}
	shutdownTelemetry, telemetryErr := observability.Init(context.Background(), "judge-service")
	if telemetryErr != nil {
		errorLogger.Error("failed to initialize OpenTelemetry", "error_type", "exporter_init")
		shutdownTelemetry = func(context.Context) error { return nil }
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := shutdownTelemetry(ctx); err != nil {
			errorLogger.Error("failed to shut down OpenTelemetry", "error_type", "shutdown")
		}
	}()

	app, cleanup, err := initApp(&bc)
	if err != nil {
		errorLogger.Error("failed to initialize judge-service", "error", err)
		os.Exit(1)
	}
	defer cleanup()

	logger.Info("starting judge-service")
	if err := app.Run(); err != nil {
		errorLogger.Error("judge-service exited with error", "error", err)
		os.Exit(1)
	}
}

func newJSONLogger(output *os.File) *slog.Logger {
	return observability.NewJSONLogger(output, "judge-service")
}

func newApp(config *conf.Bootstrap, grpcServer *kgrpc.Server, relayServer *server.RelayServer, resultConsumerServer *server.ResultConsumerServer, registrar registry.Registrar) *kratos.App {
	options := []kratos.Option{
		kratos.Name(config.GetService().GetName()),
		kratos.Version("dev"),
		kratos.Server(grpcServer, relayServer, resultConsumerServer),
		kratos.BeforeStart(resultConsumerServer.Prepare),
		kratos.Logger(newJSONLogger(os.Stdout)),
	}
	if registrar != nil {
		options = append(options, kratos.Registrar(registrar))
	}
	return kratos.New(options...)
}
