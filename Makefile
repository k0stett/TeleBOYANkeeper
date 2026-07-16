VERSION ?= 1.1.0
PACKAGES := ./cmd/... ./internal/...

.PHONY: build test vet fmt compose-config vendor release

build:
	go build -mod=vendor -buildvcs=false -trimpath \
		-ldflags="-s -w -buildid= -X main.version=$(VERSION)" \
		-o teleboyankeeper ./cmd/teleboyankeeper

test:
	go test -mod=vendor -race $(PACKAGES)

vet:
	go vet -mod=vendor $(PACKAGES)

fmt:
	gofmt -w cmd internal

compose-config:
	docker compose --env-file .env.example config --quiet

vendor:
	go mod tidy
	go mod vendor

release:
	./scripts/package-release.sh $(VERSION)
