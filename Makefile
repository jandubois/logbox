VERSITYGW_VERSION := v1.12.0
IMAGE ?= logbox:dev

.PHONY: test lint lint-chart image versitygw

# The tests need versitygw; run `make versitygw` once before them.
test:
	go test -race -count=1 ./...

lint:
	go vet ./...
	golangci-lint run

lint-chart:
	helm lint --strict --values chart/logbox/values-rancher-desktop.yaml chart/logbox

# Build the image for the local architecture. This needs BuildKit.
image:
	docker build --tag $(IMAGE) .

# Install the S3 server for the tests without adding it to go.mod.
versitygw:
	GOBIN=$(CURDIR)/bin go install github.com/versity/versitygw/cmd/versitygw@$(VERSITYGW_VERSION)
