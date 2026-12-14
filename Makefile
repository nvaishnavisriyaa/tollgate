.PHONY: build test run mocks bench up down

build:
	go build -o bin/ ./cmd/...

test:
	go test -race ./...

mocks: build
	./bin/mockllm -addr :9001 -name mock-a & ./bin/mockllm -addr :9002 -name mock-b &

run: build
	./bin/gateway -config configs/local.json

# Compare direct-to-mock vs through-gateway (start mocks with -latency 0 first).
bench: build
	./bin/loadgen -url http://localhost:9001/v1/chat/completions -n 20000 -c 32
	./bin/loadgen -url http://localhost:8080/v1/chat/completions -n 20000 -c 32

up:
	docker compose up --build

down:
	docker compose down
