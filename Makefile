BINARY := bin/image-builder

.PHONY: all build test test-acceptance test-aws-linux test-aws-windows lint clean

all: build

build:
	mkdir -p bin
	go build -o $(BINARY) ./cmd/image-builder

test:
	go test -race -v ./...

test-acceptance:
	go test -v -tags=acceptance -timeout 15m ./test/acceptance/...

test-aws-linux: build
	go test -v -tags=aws -timeout 20m -run TestLiveAWSUbuntuAMI ./test/aws/...

test-aws-windows: build
	go test -v -tags=aws -timeout 70m -run TestLiveAWSWindowsAMI ./test/aws/...

clean:
	rm -rf bin out
