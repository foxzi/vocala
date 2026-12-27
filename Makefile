VERSION ?= 0.10.0
LDFLAGS = -ldflags "-X main.version=$(VERSION)"
# Full-text search of transcripts (SQLite FTS5, ADR-0002 §8).
TAGS = -tags sqlite_fts5

.PHONY: run build test clean package deb rpm

run:
	CGO_ENABLED=1 go run $(TAGS) $(LDFLAGS) ./cmd/server/

build:
	CGO_ENABLED=1 go build $(TAGS) $(LDFLAGS) -o vocala ./cmd/server/

test:
	CGO_ENABLED=1 go test $(TAGS) -race ./...

clean:
	rm -f vocala vocala.db vocala.db-wal vocala.db-shm
	rm -rf dist/

deb: build
	mkdir -p dist
	nfpm package --packager deb --target dist/

rpm: build
	mkdir -p dist
	nfpm package --packager rpm --target dist/

package: deb rpm
