package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/example/payrail/internal/httpapi"
	"github.com/example/payrail/internal/processor"
	"github.com/example/payrail/internal/service"
	"github.com/example/payrail/internal/store"
)

func main() {
	logger := newLogger(os.Getenv("LOG_LEVEL"))
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	startupCtx, startupCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer startupCancel()

	var repository store.Repository
	var idempotency store.IdempotencyRepository
	storageMode := "in-memory"
	if databaseURL := strings.TrimSpace(os.Getenv("DATABASE_URL")); databaseURL != "" {
		postgresRepository, err := store.OpenPostgresRepository(startupCtx, databaseURL)
		if err != nil {
			logger.Error("could not initialize PostgreSQL storage", "error", err)
			os.Exit(1)
		}
		defer postgresRepository.Close()
		repository = postgresRepository
		idempotency = postgresRepository
		storageMode = "postgresql"
	} else {
		memoryRepository := store.NewMemoryRepository()
		repository = memoryRepository
		idempotency = memoryRepository
	}

	paymentProcessor := processor.NewSimulatedProcessor()
	paymentService := service.NewPaymentService(repository, paymentProcessor)

	server := &http.Server{
		Addr:              ":" + port,
		Handler:           httpapi.NewHandler(paymentService, idempotency, logger),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "error", err)
		}
	}()

	logger.Info("PayRail API starting", "port", port, "storage", storageMode, "processor", "simulated")
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server stopped unexpectedly", "error", err)
		os.Exit(1)
	}
	logger.Info("PayRail API stopped")
}

func newLogger(level string) *slog.Logger {
	var logLevel slog.Level
	switch strings.ToLower(level) {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn", "warning":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	default:
		logLevel = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
}
