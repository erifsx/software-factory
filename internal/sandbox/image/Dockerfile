# factory-agent:1b-<hash> - the image coding agents run in. It holds no secrets; the
# runner passes credentials at run time. The container runs as the host uid
# with HOME=/scratch, so everything installed here must work for any uid.
FROM node:22-bookworm-slim

ARG TARGETARCH
ARG GO_VERSION=1.27.4
ARG GO_SHA256_AMD64=7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840
ARG GO_SHA256_ARM64=3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92

RUN apt-get update \
 && apt-get install -y --no-install-recommends git make ca-certificates curl tini \
 && rm -rf /var/lib/apt/lists/* \
 && git config --system --add safe.directory /work

# Agent CLIs, pinned. Bob is not baked in: its install needs the user's licence.
RUN npm install -g --no-audit --no-fund \
      @anthropic-ai/claude-code@2.1.337 \
      @openai/codex@0.174.0 \
      opencode-ai@1.19.6 \
 && npm cache clean --force \
 && chmod -R a+rX /usr/local/lib/node_modules

# Go toolchain from the official tarball, verified against the published sha256.
RUN arch="${TARGETARCH:-$(dpkg --print-architecture)}" \
 && case "$arch" in \
      amd64) sha="$GO_SHA256_AMD64" ;; \
      arm64) sha="$GO_SHA256_ARM64" ;; \
      *) echo "unsupported architecture: $arch" >&2; exit 1 ;; \
    esac \
 && curl -fsSL -o /tmp/go.tgz "https://go.dev/dl/go${GO_VERSION}.linux-${arch}.tar.gz" \
 && echo "${sha}  /tmp/go.tgz" | sha256sum -c - \
 && tar -C /usr/local -xzf /tmp/go.tgz \
 && rm /tmp/go.tgz

ENV PATH=/usr/local/go/bin:$PATH

# A pinned factory, so the repo's Claude Code hooks (factory frame check) work
# in the container. The image tag hashes this file and the version.
ARG FACTORY_VERSION
RUN GOBIN=/usr/local/bin GOFLAGS=-mod=mod go install github.com/erifsx/software-factory/cmd/factory@${FACTORY_VERSION} \
 && rm -rf /root/go /root/.cache

WORKDIR /work
