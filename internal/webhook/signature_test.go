package webhook

import (
	"testing"
	"time"
)

func TestSignAndVerifySignature(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"id":"evt_123","type":"payment_intent.succeeded"}`)
	header := Sign("whsec_test", now, body)
	if !VerifySignature("whsec_test", header, body, 5*time.Minute, now.Add(time.Minute)) {
		t.Fatal("expected signature to verify")
	}
	if VerifySignature("wrong-secret", header, body, 5*time.Minute, now) {
		t.Fatal("signature verified with the wrong secret")
	}
	if VerifySignature("whsec_test", header, []byte(`{}`), 5*time.Minute, now) {
		t.Fatal("signature verified for a modified body")
	}
	if VerifySignature("whsec_test", header, body, time.Minute, now.Add(2*time.Minute)) {
		t.Fatal("signature outside tolerance was accepted")
	}
}
