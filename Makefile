BINARY := bin/image-builder

.PHONY: all build test test-acceptance lint clean

all: build

build:
	mkdir -p bin
	go build -o $(BINARY) ./cmd/image-builder

test:
	go test -race -v ./...

test-acceptance:
	go test -v -tags=acceptance -timeout 15m ./test/acceptance/...

clean:
	rm -rf bin out
