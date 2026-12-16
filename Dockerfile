# keep in sync with GO_VERSION in Taskfile.yml
ARG GO_VERSION=1.27.5

# ------------------------------------------------------------
FROM golang:${GO_VERSION} AS builder

WORKDIR /build

# NB: dependencies are vendored
COPY . .

ARG VERSION=dev

RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-X main.Version=${VERSION}" -o /metadock .

# ------------------------------------------------------------
FROM alpine:3.25 AS base

RUN apk add --no-cache tini curl

# ------------------------------------------------------------
FROM base AS app

RUN mkdir -p /opt/metadock/bin/

COPY --from=builder --chmod=755 /metadock /opt/metadock/bin/

COPY README.md LICENSE /opt/metadock/

ENV PORT=80

# unhealthy until credentials are loaded
HEALTHCHECK --interval=5s --start-period=30s \
  CMD curl -sSfL http://127.0.0.1:${PORT}/health/ > /dev/null

ENTRYPOINT ["/sbin/tini", "--", "/opt/metadock/bin/metadock"]
CMD ["default"]

# ------------------------------------------------------------
FROM ubuntu:24.04 AS test

ARG DEBIAN_FRONTEND=noninteractive

RUN apt-get update -qq \
 && apt-get install -qy --no-install-recommends \
      ca-certificates \
      curl \
      unzip \
 && apt-get clean \
 && rm -rf /var/lib/apt/lists/*

RUN curl -fsSL "https://awscli.amazonaws.com/awscli-exe-linux-$(uname -m).zip" -o awscli-exe-linux.zip \
 && tmpdir=$(mktemp -d) \
 && unzip -q awscli-exe-linux.zip -d "${tmpdir}" \
 && "${tmpdir}/aws/install" \
 && rm -rf awscli-exe-linux.zip "${tmpdir}"

COPY --chmod=755 test.sh /test.sh

CMD ["sleep", "infinity"]
