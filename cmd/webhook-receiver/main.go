package main

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/example/payrail/internal/webhook"
)

func main() {
	secret := strings.TrimSpace(os.Getenv("WEBHOOK_SIGNING_SECRET"))
	if secret == "" {
		slog.Error("WEBHOOK_SIGNING_SECRET is required")
		os.Exit(1)
	}
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "9000"
	}
	host := strings.TrimSpace(os.Getenv("HOST"))
	if host == "" {
		host = "127.0.0.1"
	}
	mux := http.NewServeMux()
	var processedEvents sync.Map // Demonstration only; production consumers need durable deduplication.
	mux.HandleFunc("POST /webhooks", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "invalid request body", http.StatusRequestEntityTooLarge)
			return
		}
		if !webhook.VerifySignature(secret, r.Header.Get(webhook.SignatureHeader), body, 5*time.Minute, time.Now()) {
			http.Error(w, "invalid webhook signature", http.StatusUnauthorized)
			return
		}
		eventID := r.Header.Get("PayRail-Event-Id")
		if eventID == "" {
			http.Error(w, "missing event ID", http.StatusBadRequest)
			return
		}
		if _, duplicate := processedEvents.LoadOrStore(eventID, struct{}{}); duplicate {
			slog.Info("verified duplicate webhook; skipping business effect", "event_id", eventID)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		slog.Info("verified webhook received",
			"event_id", eventID,
			"delivery_id", r.Header.Get("PayRail-Delivery-Id"),
			"body", string(body),
		)
		w.WriteHeader(http.StatusNoContent)
	})
	server := &http.Server{Addr: net.JoinHostPort(host, port), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	slog.Info("webhook receiver listening", "address", net.JoinHostPort(host, port))
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("webhook receiver stopped", "error", err)
		os.Exit(1)
	}
}
