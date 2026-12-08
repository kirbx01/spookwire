VERSION ?= dev

.PHONY: build test race vet fmt check demo docker clean verify

build:
	go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/spookwire ./cmd/spookwire

test:
	go test ./...

race:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -l -w .

check: vet build test race

demo:
	sh scripts/demo.sh

docker:
	docker build --build-arg VERSION=$(VERSION) -t spookwire:$(VERSION) .

clean:
	rm -rf bin dist

verify:
	go mod verify
