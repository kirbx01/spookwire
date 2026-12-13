VERSION ?= dev

.PHONY: build test race vet fmt fmt-check check demo docker clean verify

build:
	go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/spookwire ./cmd/spookwire

test:
	go test ./...

race:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

fmt-check:
	@test -z "$$(gofmt -l .)" || (gofmt -l .; exit 1)

check: fmt-check vet build test race

demo:
	sh scripts/demo.sh

docker:
	docker build --build-arg VERSION=$(VERSION) -t spookwire:$(VERSION) .

clean:
	rm -rf bin dist

verify:
	go mod verify
