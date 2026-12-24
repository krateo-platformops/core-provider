# Build phase
# Built on the runner's own platform for the target one: Go cross-compiles (CGO is off), so no compiler runs under
# emulation. Nothing below may run the compiled binary, and no tool of this platform may edit it: that is
# why the symbols go with -s -w and not with strip, which knows only its own architecture.
FROM --platform=$BUILDPLATFORM golang:1.26.10-bookworm AS builder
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
# TARGETOS and TARGETARCH come from the builder, one pair per platform. Declared above FROM they would be empty
# here, go would build for the runner, and the arm64 image would hold an amd64 program with every check green.
# So the build reads back what it made; go version only reads the file. (Not grep -q: under pipefail it
# can end the build by closing the pipe early.)
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GO111MODULE=on go build \
      -ldflags "-s -w -X main.buildVersion=${VERSION:-dev} -X main.buildCommit=${COMMIT_HASH:-unknown}" \
      -o /bin/manager main.go && \
    : "${TARGETARCH:?is not set in this stage}" && \
    go version -m /bin/manager | grep "GOARCH=$TARGETARCH\$" >/dev/null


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
