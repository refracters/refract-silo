# Refract for Silo

VERSION   ?= 0.1.0
PLATFORMS := linux/amd64 linux/arm64 darwin/arm64
GO        ?= go
LDFLAGS   := -s -w -X main.version=$(VERSION)
SHA256    := $(shell command -v sha256sum >/dev/null 2>&1 && echo sha256sum || echo shasum -a 256)

.PHONY: build build-all checksums repository test vet manifest clean

## build: the plugin for this machine, as ./refract-silo
build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o refract-silo .

## build-all: one binary per supported platform, as dist/plugin-<os>-<arch>
build-all:
	@mkdir -p dist
	@set -e; for platform in $(PLATFORMS); do \
		os=$${platform%/*}; arch=$${platform#*/}; \
		echo "build $$os/$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o dist/plugin-$$os-$$arch .; \
	done

## checksums: dist/checksums.txt for the binaries in dist/
checksums: build-all
	cd dist && $(SHA256) plugin-* > checksums.txt

## repository: dist/manifest.json, the repository index Silo reads
repository: checksums
	$(GO) run ./tools/repoindex -version $(VERSION) -checksums dist/checksums.txt -out dist/manifest.json

## test: unit tests against a fake Refract API
test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

## manifest: print the manifest the plugin serves
manifest: build
	./refract-silo manifest

clean:
	rm -rf dist refract-silo
