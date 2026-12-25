.PHONY: build test test-integration lint check

build:
	go build -o bin/functions ./cmd/functions

test:
	go test -race ./...

# Needs BASEVEO_FUNCTIONS_TEST_DATABASE_URL pointing at a disposable database, as a superuser: the
# tests create roles and drop the schema baseveo_functions.
test-integration:
	go test -race -count=1 -tags integration ./...

lint:
	golangci-lint run ./...

check: lint test build
