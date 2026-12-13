.PHONY: build serve test lint docker-up docker-down
build:
	go build -o voice_agent ./cmd/voice_agent
serve:
	go run ./cmd/voice_agent
test:
	go test -race ./...
lint:
	go vet ./...
docker-up:
	docker compose -f config/docker-compose.yml up --build -d
docker-down:
	docker compose -f config/docker-compose.yml down
