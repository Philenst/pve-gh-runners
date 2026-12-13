VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test dist clean
build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o pve-gh-runners ./cmd/pve-gh-runners
test:
	go vet ./... && go test -race ./...
dist:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '$(LDFLAGS)' -o dist/pve-gh-runners-linux-amd64 ./cmd/pve-gh-runners
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags '$(LDFLAGS)' -o dist/pve-gh-runners-linux-arm64 ./cmd/pve-gh-runners
clean:
	rm -rf pve-gh-runners dist
