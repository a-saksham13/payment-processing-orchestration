package store

import (
	"bytes"
	"testing"
)

func TestIdempotencyReservationReplayAndFingerprintConflict(t *testing.T) {
	repository := NewMemoryRepository()

	first, err := repository.BeginIdempotency("POST /v1/payment_intents", "key-1", "hash-a")
	if err != nil {
		t.Fatal(err)
	}
	if first.Decision != IdempotencyReserved {
		t.Fatalf("first decision = %q, want reserved", first.Decision)
	}

	inProgress, err := repository.BeginIdempotency("POST /v1/payment_intents", "key-1", "hash-a")
	if err != nil {
		t.Fatal(err)
	}
	if inProgress.Decision != IdempotencyInProgress {
		t.Fatalf("in-progress decision = %q, want in_progress", inProgress.Decision)
	}

	if err := repository.CompleteIdempotency("POST /v1/payment_intents", "key-1", 201, "application/json", []byte(`{"id":"pi_123"}`)); err != nil {
		t.Fatal(err)
	}

	replay, err := repository.BeginIdempotency("POST /v1/payment_intents", "key-1", "hash-a")
	if err != nil {
		t.Fatal(err)
	}
	if replay.Decision != IdempotencyReplay || replay.StatusCode != 201 || replay.ContentType != "application/json" {
		t.Fatalf("unexpected replay result: %+v", replay)
	}
	if !bytes.Equal(replay.Body, []byte(`{"id":"pi_123"}`)) {
		t.Fatalf("replay body = %s", replay.Body)
	}

	conflict, err := repository.BeginIdempotency("POST /v1/payment_intents", "key-1", "hash-b")
	if err != nil {
		t.Fatal(err)
	}
	if conflict.Decision != IdempotencyKeyConflict {
		t.Fatalf("conflict decision = %q, want key_conflict", conflict.Decision)
	}
}

func TestAbandonIdempotencyReservationAllowsRetry(t *testing.T) {
	repository := NewMemoryRepository()
	_, err := repository.BeginIdempotency("POST /v1/payment_intents", "key-2", "hash-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.AbandonIdempotency("POST /v1/payment_intents", "key-2"); err != nil {
		t.Fatal(err)
	}

	retry, err := repository.BeginIdempotency("POST /v1/payment_intents", "key-2", "hash-a")
	if err != nil {
		t.Fatal(err)
	}
	if retry.Decision != IdempotencyReserved {
		t.Fatalf("retry decision = %q, want reserved", retry.Decision)
	}
}
