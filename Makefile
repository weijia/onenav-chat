.PHONY: run build test vet fmt docker tidy

run:
	go run ./cmd/server

build:
	CGO_ENABLED=0 go build -trimpath -o bin/onenav-chat ./cmd/server

test:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -l -w .

docker:
	docker build -t onenav-chat .

tidy:
	go mod tidy
