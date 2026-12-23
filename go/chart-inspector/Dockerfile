# Build environment
# -----------------
# Built on the runner's own platform for the target one: Go cross-compiles (CGO is off), so no compiler runs under
# emulation. Nothing below may run the compiled binary, and no tool of this platform may edit it: that is
# why the symbols go with -s -w and not with strip, which knows only its own architecture.
FROM --platform=$BUILDPLATFORM golang:1.26.10-bookworm AS builder
LABEL stage=builder

ARG DEBIAN_FRONTEND=noninteractive
SHELL ["/bin/bash", "-o", "pipefail", "-c"]

# chart-inspector local-replaces its sibling modules (../composition-dynamic-controller,
# ../core-provider), so the build context is the go/ workspace: copy the whole tree so the
# replaces resolve, then build the chart-inspector module.
WORKDIR /src
COPY . .
WORKDIR /src/chart-inspector
RUN go mod download
# Build stamp (#105). These come from build_args in release-{tag,pullrequest}.yaml; an unset ARG
# leaves main.go's "dev"/"unknown" defaults, so a local `docker build` is honestly labelled rather
# than claiming to be a release.
ARG VERSION
ARG COMMIT_HASH
# TARGETOS and TARGETARCH come from the builder, one pair per platform.
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GO111MODULE=on go build -a \
      -ldflags "-s -w -X main.buildVersion=${VERSION:-dev} -X main.buildCommit=${COMMIT_HASH:-unknown}" \
      -o /bin/webservice ./main.go

# Deployment environment
# ----------------------
FROM gcr.io/distroless/static:nonroot
COPY --from=builder /bin/webservice /bin/webservice
USER nonroot:nonroot
ENTRYPOINT ["/bin/webservice"]
