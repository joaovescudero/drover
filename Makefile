VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/joaovescudero/drover/internal/buildinfo.version=$(VERSION)
BIN := bin/drover

.PHONY: build test vet lint-comments comments-baseline validate release docker clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/drover

test:
	go test ./...

vet:
	go vet ./...

lint-comments:
	go run ./tools/comments check

comments-baseline:
	go run ./tools/comments baseline

validate: build
	$(BIN) validate examples/projects

# Static binaries for every worker host.
release:
	@for t in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do \
	  os=$${t%/*}; arch=$${t#*/}; \
	  echo "building $$os/$$arch"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags '$(LDFLAGS)' \
	    -o bin/drover-$$os-$$arch ./cmd/drover || exit 1; \
	done

# Control plane image (see deploy/docker).
docker:
	docker build --build-arg VERSION=$(VERSION) -t drover:$(VERSION) -t drover:latest .

clean:
	rm -rf bin
