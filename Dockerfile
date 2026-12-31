# syntax=docker/dockerfile:1
# Builds on the runner's own platform and cross-compiles, so multi-arch builds
# (linux/amd64, linux/arm64) need no emulation.
#
# Base images are pinned by digest, so a moved tag cannot change what is built;
# Dependabot (.github/dependabot.yml) proposes the updates.
#
#   core (default):  docker build -t mg-server-gate .
#   agent:           docker build --target agent -t mg-server-gate-agent .
#   deploy runner:   docker build --target runner -t mg-server-gate-runner .
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG IMAGE=ghcr.io/magdyelsayyad/mg-server-gate:latest
ARG AGENT_IMAGE=ghcr.io/magdyelsayyad/mg-server-gate-agent:latest
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION} -X main.image=${IMAGE} -X main.agentImage=${AGENT_IMAGE}" \
    -o /out/mg-gate ./cmd/gate && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION} -X main.image=${AGENT_IMAGE}" \
    -o /out/mg-agent ./cmd/agent

# distroless/static: CA certificates and tzdata, no shell or package manager.
# Runs as root because the Docker socket and the host's /proc need it; compose
# drops every capability and mounts the filesystem read-only.
FROM gcr.io/distroless/static-debian12@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2 AS agent
LABEL org.opencontainers.image.source=https://github.com/MagdyElsayyad/mg-server-manager
ARG VERSION=dev
LABEL org.opencontainers.image.version=$VERSION
COPY --from=build /out/mg-agent /mg-agent
ENV GOMEMLIMIT=48MiB GOGC=75
EXPOSE 7443
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/mg-agent", "healthcheck"]
ENTRYPOINT ["/mg-agent"]

# What app deploys run in: one short-lived container per deploy, started by the core
# or an agent with the host's Docker socket and the app's folder. docker:cli brings
# the docker CLI with the compose and buildx plugins.
FROM docker:cli@sha256:cc8dfc3346c62e18fef4a763004e6a4a09edbe23c2796b5a531bc416fea27439 AS runner
LABEL org.opencontainers.image.source=https://github.com/MagdyElsayyad/mg-server-manager
ARG VERSION=dev
LABEL org.opencontainers.image.version=$VERSION
RUN apk add --no-cache git openssh-client bash curl ca-certificates restic

# The core is the last stage, so a plain `docker build` makes it.
FROM gcr.io/distroless/static-debian12@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2 AS core
LABEL org.opencontainers.image.source=https://github.com/MagdyElsayyad/mg-server-manager
ARG VERSION=dev
LABEL org.opencontainers.image.version=$VERSION
COPY --from=build /out/mg-gate /mg-gate
ENV GOMEMLIMIT=48MiB GOGC=75
EXPOSE 7070
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/mg-gate", "healthcheck"]
ENTRYPOINT ["/mg-gate"]
