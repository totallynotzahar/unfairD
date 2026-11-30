.PHONY: verify smoke build clean

BINARY := ./bin/unfaird

verify:
	CGO_ENABLED=0 go vet ./...
	CGO_ENABLED=1 go test -race -count=1 ./...
	CGO_ENABLED=0 go test -count=1 ./...
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/unfaird

smoke: verify
	$(BINARY) topology
	$(BINARY) dry-run --config ./configs/config.hjson

build:
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/unfaird

clean:
	rm -rf ./bin
