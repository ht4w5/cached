# Build identity: linked into internal/identity and exposed by `-v`,
# /api/config, and cached_build_info on /metrics.
BINARY := bin/cached
MODULE := github.com/ht4w5/cached
IDENT  := $(MODULE)/internal/identity

VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo unknown)
COMMIT  ?= $(shell git describe --always --dirty --match="" 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
DIRTY   ?= $(shell if ! git rev-parse --git-dir >/dev/null 2>&1; then echo unknown; \
	elif git diff-index --quiet HEAD -- 2>/dev/null; then echo false; else echo true; fi)

LDFLAGS := -X '$(IDENT).version=$(VERSION)' -X '$(IDENT).commit=$(COMMIT)' \
	-X '$(IDENT).buildDate=$(DATE)' -X '$(IDENT).dirtyFlag=$(DIRTY)'

.PHONY: build e2e dev replay

all: build

# Offline retention replay (docs/replay.md): the tracked simulator over
# operator-local 24h datasets (gitignored, never committed). CONFIGS are
# comma specs: capGiB,shards,weight,maxEntryGiB,sketchBits[,windowRatio,
# protectedRatio,syncFillMiB[,largeShards,largeQuotaGiB[,sizeAdmit
# [,sketchAgingAdds[,greedyMode]]]]]. The defaults below are the generic
# sensitivity matrix at documented production scale; keep site-tuned
# profiles in local notes and pass them via REPLAY_CONFIGS="...".
REPLAY_DIR ?= .dev/replay-24h
REPLAY_CONFIGS ?= "64,8,bytes,6.25,23" "64,8,hybrid,6.25,23" "64,8,requests,6.25,23" "64,8,bytes,1,23"

replay:
	go run ./scripts/replay -dir $(REPLAY_DIR) $(REPLAY_CONFIGS)

build:
	mkdir -p $(dir $(BINARY))
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/cached

e2e:
	scripts/e2e.sh

dev:
	scripts/dev.sh
