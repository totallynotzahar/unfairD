.PHONY: verify smoke build clean arch-pkg arch-install

BINARY := ./bin/unfaird

verify:
	CGO_ENABLED=0 go vet ./...
	CGO_ENABLED=1 go test -race -count=1 ./...
	CGO_ENABLED=0 go test -count=1 ./...
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/unfaird

smoke: verify
	$(BINARY) topology
	$(BINARY) dry-run --config ./configs/config.hjson
	$(BINARY) doctor --config ./configs/config.hjson --unit ./packaging/systemd/unfaird.service
	$(BINARY) profile list --config ./configs/config.hjson
	$(BINARY) profile show --config ./configs/config.hjson osu
	$(BINARY) ananicy preview --config ./configs/config.hjson

build:
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/unfaird

arch-pkg:
	./packaging/arch/install.sh --pkg-only

arch-install:
	./packaging/arch/install.sh

clean:
	rm -rf ./bin ./dist
