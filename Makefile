.PHONY: build build-docker test integration e2e check clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o bin/inference-gate ./cmd/inference-gate

DOCKER_PLATFORM ?= linux/amd64
build-docker:
	mkdir -p bin
	docker buildx build --platform $(DOCKER_PLATFORM) --target artifact --output type=local,dest=dist .
	install -Dm755 dist/inference-gate bin/inference-gate

test:
	go test -race -count=1 ./internal/...

integration:
	go test -race -count=1 ./internal/gate -run Integration

e2e:
	go test -count=1 -v ./e2e

check:
	go vet ./...
	go test -race -count=1 ./...

clean:
	rm -rf bin coverage.out
