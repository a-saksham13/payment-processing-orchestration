package service

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/example/payrail/internal/domain"
	"github.com/example/payrail/internal/store"
)

var supportedWebhookEvents = map[string]struct{}{
	"payment_intent.created":                   {},
	"payment_intent.requires_action":           {},
	"payment_intent.payment_failed":            {},
	"payment_intent.processing":                {},
	"payment_intent.amount_capturable_updated": {},
	"payment_intent.succeeded":                 {},
	"payment_intent.canceled":                  {},
	"refund.created":                           {},
	"refund.updated":                           {},
	"payout.paid":                              {},
}

type WebhookService struct {
	repo store.WebhookRepository
	now  func() time.Time
}

func NewWebhookService(repo store.WebhookRepository) *WebhookService {
	return &WebhookService{repo: repo, now: time.Now}
}

func (s *WebhookService) CreateEndpoint(rawURL string, eventTypes []string) (domain.WebhookEndpoint, error) {
	rawURL = strings.TrimSpace(rawURL)
	parsed, err := url.ParseRequestURI(rawURL)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return domain.WebhookEndpoint{}, BadRequest("url must be an absolute HTTP(S) URL without user information or a fragment")
	}
	if err := validateWebhookSchemeAndHost(parsed); err != nil {
		return domain.WebhookEndpoint{}, BadRequest(err.Error())
	}
	if len(eventTypes) == 0 {
		eventTypes = []string{"*"}
	}
	if len(eventTypes) > 20 {
		return domain.WebhookEndpoint{}, BadRequest("at most 20 event types may be subscribed")
	}
	unique := make(map[string]struct{}, len(eventTypes))
	normalized := make([]string, 0, len(eventTypes))
	for _, eventType := range eventTypes {
		eventType = strings.TrimSpace(eventType)
		if eventType == "" {
			return domain.WebhookEndpoint{}, BadRequest("event types cannot contain empty values")
		}
		if eventType != "*" {
			if _, ok := supportedWebhookEvents[eventType]; !ok {
				return domain.WebhookEndpoint{}, BadRequest("unsupported webhook event type: " + eventType)
			}
		}
		if _, exists := unique[eventType]; !exists {
			unique[eventType] = struct{}{}
			normalized = append(normalized, eventType)
		}
	}
	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return domain.WebhookEndpoint{}, Internal("could not generate webhook signing secret")
	}
	now := s.now().UTC()
	endpoint := domain.WebhookEndpoint{
		ID: newID("we"), URL: parsed.String(), Enabled: true,
		EventTypes: normalized, SigningSecret: "whsec_" + hex.EncodeToString(secretBytes),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.repo.CreateWebhookEndpoint(endpoint); err != nil {
		return domain.WebhookEndpoint{}, Internal("could not create webhook endpoint")
	}
	return endpoint, nil
}

func validateWebhookSchemeAndHost(parsed *url.URL) error {
	host := parsed.Hostname()
	if host == "" {
		return errInvalidWebhookURL()
	}
	if parsed.Scheme == "http" {
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return BadRequest("webhook URLs must use HTTPS; plain HTTP is allowed only for localhost or a loopback IP during local development")
		}
		return nil
	}
	if parsed.Scheme != "https" {
		return BadRequest("webhook URL scheme must be https")
	}
	if strings.EqualFold(host, "localhost") {
		return BadRequest("use HTTP for localhost during local development")
	}
	return nil
}

func errInvalidWebhookURL() error {
	return BadRequest("webhook URL must include a hostname")
}

func (s *WebhookService) GetEndpoint(id string) (domain.WebhookEndpoint, error) {
	endpoint, err := s.repo.GetWebhookEndpoint(id)
	if err != nil {
		return domain.WebhookEndpoint{}, MapStoreError(err, "webhook endpoint")
	}
	return endpoint, nil
}

func (s *WebhookService) ListEndpoints() ([]domain.WebhookEndpoint, error) {
	// An empty event type is not a filter in the repository. Listing all
	// configured endpoints is useful for the local developer dashboard/API.
	return s.repo.ListAllWebhookEndpoints()
}

func (s *WebhookService) SetEndpointEnabled(id string, enabled bool) error {
	if err := s.repo.SetWebhookEndpointEnabled(id, enabled, s.now().UTC()); err != nil {
		return MapStoreError(err, "webhook endpoint")
	}
	return nil
}

func (s *WebhookService) GetDelivery(id string) (domain.WebhookDelivery, error) {
	delivery, err := s.repo.GetWebhookDelivery(id)
	if err != nil {
		return domain.WebhookDelivery{}, MapStoreError(err, "webhook delivery")
	}
	return delivery, nil
}

func (s *WebhookService) ListDeliveries(endpointID string, limit int) ([]domain.WebhookDelivery, error) {
	items, err := s.repo.ListWebhookDeliveries(endpointID, limit)
	if err != nil {
		return nil, MapStoreError(err, "webhook endpoint")
	}
	return items, nil
}

func (s *WebhookService) ListDeliveryAttempts(deliveryID string) ([]domain.WebhookDeliveryAttempt, error) {
	items, err := s.repo.ListWebhookDeliveryAttempts(deliveryID)
	if err != nil {
		return nil, MapStoreError(err, "webhook delivery")
	}
	return items, nil
}

func (s *WebhookService) ReplayDelivery(id string) error {
	if err := s.repo.ReplayWebhookDelivery(id, s.now().UTC()); err != nil {
		return MapStoreError(err, "webhook delivery")
	}
	return nil
}
