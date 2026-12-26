# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: SUSE LLC
# SPDX-FileCopyrightText: The Rancher Desktop Authors

VERSITYGW_VERSION := v1.12.0
GOLANGCI_LINT_VERSION := v2.16.0
IMAGE ?= logbox:dev
BINDIR ?= /usr/local/bin

.PHONY: test lint lint-chart image install versitygw

# The tests need versitygw; run `make versitygw` once before them.
test:
	go test -race -count=1 ./...

lint:
	go vet ./...
	GOOS=windows go vet ./...
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run

lint-chart:
	helm lint --strict --values chart/logbox/values-rancher-desktop.yaml chart/logbox

# Build the image for the local architecture. This needs BuildKit.
image:
	docker build --tag $(IMAGE) .

# Install logbox in BINDIR, which must be an absolute path.
install:
	GOBIN=$(BINDIR) go install ./cmd/logbox

# Install the S3 server for the tests without adding it to go.mod.
versitygw:
	GOBIN=$(CURDIR)/bin go install github.com/versity/versitygw/cmd/versitygw@$(VERSITYGW_VERSION)
