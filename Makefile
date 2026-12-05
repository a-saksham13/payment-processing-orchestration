.PHONY: run run-postgres compose-up test vet fmt check

run:
	go run ./cmd/payrail

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w ./cmd ./internal

check: fmt test vet

run-postgres:
	go run -tags postgres ./cmd/payrail

compose-up:
	docker compose up --build
