package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/example/payrail/internal/httpapi"
	"github.com/example/payrail/internal/processor"
	"github.com/example/payrail/internal/service"
	"github.com/example/payrail/internal/store"
	"github.com/example/payrail/internal/worker"
)

func main() {
	logger := newLogger(os.Getenv("LOG_LEVEL"))
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	host := strings.TrimSpace(os.Getenv("HOST"))
	if host == "" {
		host = "127.0.0.1"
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
	processingFeeBPS := parseFeeBPS(os.Getenv("PROCESSING_FEE_BPS"), logger)
	paymentService := service.NewPaymentService(repository, paymentProcessor, processingFeeBPS)
	webhookService := service.NewWebhookService(repository)
	financialService := service.NewFinancialService(repository, paymentProcessor)

	server := &http.Server{
		Addr:              net.JoinHostPort(host, port),
		Handler:           httpapi.NewHandler(paymentService, webhookService, idempotency, logger, financialService),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	hostname, _ := os.Hostname()
	workerID := fmt.Sprintf("%s-%d", hostname, os.Getpid())
	workerConfig := worker.DefaultConfig(workerID)
	workerConfig.PollInterval = worker.ParsePositiveDuration(os.Getenv("WEBHOOK_POLL_INTERVAL"), workerConfig.PollInterval)
	workerConfig.BatchSize = worker.ParsePositiveInt(os.Getenv("WEBHOOK_BATCH_SIZE"), workerConfig.BatchSize)
	workerConfig.Concurrency = worker.ParsePositiveInt(os.Getenv("WEBHOOK_CONCURRENCY"), workerConfig.Concurrency)
	workerConfig.MaxAttempts = worker.ParsePositiveInt(os.Getenv("WEBHOOK_MAX_ATTEMPTS"), workerConfig.MaxAttempts)
	workerConfig.LeaseDuration = worker.ParsePositiveDuration(os.Getenv("WEBHOOK_LEASE_DURATION"), workerConfig.LeaseDuration)
	workerConfig.RequestTimeout = worker.ParsePositiveDuration(os.Getenv("WEBHOOK_REQUEST_TIMEOUT"), workerConfig.RequestTimeout)
	workerConfig.BaseRetryDelay = worker.ParsePositiveDuration(os.Getenv("WEBHOOK_BASE_RETRY_DELAY"), workerConfig.BaseRetryDelay)
	workerConfig.MaxRetryDelay = worker.ParsePositiveDuration(os.Getenv("WEBHOOK_MAX_RETRY_DELAY"), workerConfig.MaxRetryDelay)
	webhookRunner, err := worker.NewWebhookRunner(repository, repository, workerConfig, logger)
	if err != nil {
		logger.Error("invalid webhook worker configuration", "error", err)
		return
	}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		webhookRunner.Run(ctx)
	}()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "error", err)
		}
	}()

	logger.Info("PayRail API starting", "address", net.JoinHostPort(host, port), "storage", storageMode, "processor", "simulated", "processing_fee_bps", processingFeeBPS)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server stopped unexpectedly", "error", err)
		stop()
	}
	<-workerDone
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

func parseFeeBPS(raw string, logger *slog.Logger) int64 {
	if strings.TrimSpace(raw) == "" {
		return 290
	}
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value < 0 || value > 10000 {
		logger.Warn("invalid PROCESSING_FEE_BPS; using illustrative default of 290", "value", raw)
		return 290
	}
	return value
}
