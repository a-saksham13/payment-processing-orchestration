.PHONY: run test vet fmt check

run:
	go run ./cmd/payrail

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w ./cmd ./internal

check: fmt test vet
