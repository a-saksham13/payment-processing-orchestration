package service

import (
	"strings"
	"testing"

	"github.com/example/payrail/internal/store"
)

func TestCreateWebhookEndpointGeneratesSecretAndDefaultsToAllEvents(t *testing.T) {
	repo := store.NewMemoryRepository()
	svc := NewWebhookService(repo)
	endpoint, err := svc.CreateEndpoint("http://localhost:9000/webhooks", nil)
	if err != nil {
		t.Fatalf("CreateEndpoint() error = %v", err)
	}
	if !strings.HasPrefix(endpoint.SigningSecret, "whsec_") || len(endpoint.SigningSecret) < 40 {
		t.Fatalf("unexpected signing secret format: %q", endpoint.SigningSecret)
	}
	if !endpoint.Enabled || len(endpoint.EventTypes) != 1 || endpoint.EventTypes[0] != "*" {
		t.Fatalf("unexpected endpoint defaults: %#v", endpoint)
	}
	stored, err := svc.GetEndpoint(endpoint.ID)
	if err != nil || stored.SigningSecret != endpoint.SigningSecret {
		t.Fatalf("stored endpoint secret mismatch: %#v, %v", stored, err)
	}
}

func TestCreateWebhookEndpointRequiresHTTPSOutsideLoopback(t *testing.T) {
	svc := NewWebhookService(store.NewMemoryRepository())
	if _, err := svc.CreateEndpoint("http://example.com/webhook", nil); err == nil {
		t.Fatal("expected plain HTTP outside loopback to be rejected")
	}
	if _, err := svc.CreateEndpoint("ftp://localhost/webhook", nil); err == nil {
		t.Fatal("expected non-HTTP scheme to be rejected")
	}
	if _, err := svc.CreateEndpoint("https://example.com/webhook", []string{"payment_intent.fake"}); err == nil {
		t.Fatal("expected unsupported event type to be rejected")
	}
}
