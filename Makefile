.PHONY: run run-postgres run-receiver compose-up test test-race vet fmt check

run:
	go run ./cmd/payrail

test:
	go test ./...

test-race:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w ./cmd ./internal

check: fmt test vet

run-postgres:
	go run -tags postgres ./cmd/payrail

run-receiver:
	go run ./cmd/webhook-receiver

compose-up:
	docker compose up --build
