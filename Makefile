.PHONY: run run-postgres run-receiver compose-up loadtest test test-race vet fmt check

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

loadtest:
	go run ./cmd/loadtest -base-url $${BASE_URL:-http://127.0.0.1:8080} -warmup $${WARMUP:-3s} -duration $${DURATION:-15s} -concurrency $${CONCURRENCY:-8} -json $${REPORT:-benchmark-results.json}

compose-up:
	docker compose up --build
