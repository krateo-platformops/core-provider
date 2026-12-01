# Build phase
FROM golang:1.26.10-bookworm AS builder
LABEL stage=builder

ARG DEBIAN_FRONTEND=noninteractive

SHELL ["/bin/bash", "-o", "pipefail", "-c"]
# hadolint ignore=DL3008
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates openssl git tzdata && \
  update-ca-certificates && \
  rm -rf /var/lib/apt/lists/*

WORKDIR /src

COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

COPY main.go main.go
COPY apis/ apis/
COPY internal/ internal/
# pkg/pullsecret is imported by internal/tools/resolvers (and by chart-inspector across modules).
COPY pkg/ pkg/

# Build
# Build stamp (#105). These come from build_args in release-{tag,pullrequest}.yaml; an unset ARG
# leaves main.go's "dev"/"unknown" defaults, so a local `docker build` is honestly labelled rather
# than claiming to be a release.
ARG VERSION
ARG COMMIT_HASH
RUN CGO_ENABLED=0 GO111MODULE=on go build -a \
      -ldflags "-X main.buildVersion=${VERSION:-dev} -X main.buildCommit=${COMMIT_HASH:-unknown}" \
      -o /bin/manager main.go && \
    strip /bin/manager


# Deployment environment
# ----------------------
FROM golang:1.26.10-alpine

ENV GOCACHE='/tmp/.cache'
RUN mkdir -p "$GOCACHE/go-build" && chmod -R 1777 "$GOCACHE"

# Run as a non-root user (DS-0002).
RUN addgroup -g 65532 -S nonroot && \
    adduser -u 65532 -S nonroot -G nonroot

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /bin/manager /bin/manager

USER 65532:65532

ENTRYPOINT ["/bin/manager"]
