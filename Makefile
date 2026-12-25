VERSITYGW_VERSION := v1.12.0

.PHONY: test lint versitygw

# The tests need versitygw; run `make versitygw` once before them.
test:
	go test -race -count=1 ./...

lint:
	go vet ./...
	golangci-lint run

# Install the S3 server for the tests without adding it to go.mod.
versitygw:
	GOBIN=$(CURDIR)/bin go install github.com/versity/versitygw/cmd/versitygw@$(VERSITYGW_VERSION)
