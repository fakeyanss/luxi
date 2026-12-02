CURDIR := $(shell pwd)
BUILD_COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
VERSION ?= $(shell git describe --tags --abbrev=0 2>/dev/null || echo dev)
LDFLAGS := -X github.com/fakeyanss/luxi/internal/app.Version=$(VERSION)

all: test vet build

set-env:
	go mod download

test: set-env
	go test ./...

vet: set-env
	go vet ./...

build: set-env
	mkdir -p $(CURDIR)/target
	go build -ldflags "$(LDFLAGS)" -o $(CURDIR)/target/luxi ./cmd/luxi

run: set-env
	go run ./cmd/luxi -c $(CURDIR)/conf/default.yaml

e2e: build
	bash $(CURDIR)/scripts/e2e.sh

e2e-nfs: build
	LUXI_E2E_BACKEND=nfs bash $(CURDIR)/scripts/e2e.sh

compat: set-env
	go test -count=1 -v ./internal/compat

e2e-backends: set-env
	go test -count=1 -v ./internal/backend/s3proxy ./internal/backend/webdav

e2e-providers: set-env
	go test -count=1 -v ./internal/backend/... ./internal/providers/... ./internal/config/... ./internal/app/...

clean:
	rm -rf $(CURDIR)/target

.PHONY: all set-env test vet build run e2e e2e-nfs compat e2e-backends e2e-providers clean
