GO ?= go
# gotd/td tg package is heavy to compile: serialize + keep tmp off small tmpfs
export GOFLAGS ?= -p=1
export GOTMPDIR ?= $(HOME)/.cache/gotmp
export TMPDIR ?= $(HOME)/.cache/gotmp

.PHONY: web build test vet run
web:
	cd web && npm install && npm run build
	rm -rf cmd/server/webdist
	cp -r web/dist cmd/server/webdist

build: web
	$(GO) build -o tgagent ./cmd/server

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

run: build
	./tgagent
