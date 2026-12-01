build:
	go build -v .

test:
	go test .

lint:
	golangci-lint run

fmt:
	golangci-lint fmt

# Integration test: loads the plugin in Traefik with Docker Compose.
test-e2e:
	./e2e/docker/run.sh
