# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: SUSE LLC
# SPDX-FileCopyrightText: The Rancher Desktop Authors

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /logbox ./cmd/logbox

FROM scratch
LABEL org.opencontainers.image.source="https://github.com/rancher-sandbox/rancher-desktop-logbox" \
      org.opencontainers.image.licenses="Apache-2.0"
# Logbox needs the CA certificates for its requests to GitHub and S3.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /logbox /logbox
# Kubernetes can check that the user isn't root only if the ID is a number.
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/logbox"]
CMD ["serve"]
