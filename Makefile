.PHONY: build build-windows clean vet test test-race smoke run-proxy run-backend docker-up docker-down help

all: build

build:
	@echo "Building GoProxy..."
	@go build -trimpath -ldflags="-s -w" -o goproxy ./cmd/goproxy
	@go build -tags testserver -trimpath -ldflags="-s -w" -o test_server ./cmd/goproxy/test_server.go
	@echo "Build complete!"

build-windows:
	@echo "Building GoProxy for Windows..."
	@go build -trimpath -ldflags="-s -w" -o goproxy.exe ./cmd/goproxy
	@go build -tags testserver -trimpath -ldflags="-s -w" -o test_server.exe ./cmd/goproxy/test_server.go
	@echo "Build complete!"

clean:
	@rm -f goproxy goproxy.exe test_server test_server.exe coverage.out

vet:
	@go vet ./...

test: vet
	@go test -v ./...

test-race:
	@go test -race ./...

smoke:
	@curl -sf http://localhost:8080/health && echo ""
	@curl -sf http://localhost:8080/ready && echo ""
	@curl -sf http://localhost:8080/metrics.json

run-proxy:
	@./goproxy -backend http://localhost:8081

run-backend:
	@./test_server

docker-up:
	@docker compose up -d --build

docker-down:
	@docker compose down

help:
	@echo "Available targets:"
	@echo "  build         - Build proxy and test backend binaries"
	@echo "  build-windows - Build Windows .exe binaries"
	@echo "  clean         - Remove build artifacts"
	@echo "  vet           - Run go vet"
	@echo "  test          - Run go vet and automated unit/integration tests"
	@echo "  test-race     - Run tests with race detector (requires CGO)"
	@echo "  smoke         - Smoke-test live endpoints on localhost:8080"
	@echo "  run-proxy     - Run GoProxy locally on :8080"
	@echo "  run-backend   - Run test backend locally on :8081"
	@echo "  docker-up     - Start backend + proxy + Prometheus via Docker Compose"
	@echo "  docker-down   - Stop Docker Compose stack"
