.PHONY: build test vet lint ci run up down

build:
	go build -o bin/ ./cmd/...

test:
	go test -race ./...

vet:
	go vet ./...

lint:
	golangci-lint run ./...

ci: vet lint test

run:
	go run ./cmd/gateway -config config.example.yaml

up:
	docker compose -f deploy/docker-compose.yml up --build -d

down:
	docker compose -f deploy/docker-compose.yml down
