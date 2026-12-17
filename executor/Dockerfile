# syntax=docker/dockerfile:1.7

# Code executor: Go service + isolate + Python with scientific packages.
#
# isolate needs extra container privileges to create its sandboxes; see
# docker-compose.yml and docker/README.md for the required run options.

ARG GO_VERSION=1.26
# isolate package version from its Debian repository. The capability set,
# seccomp profile and AppArmor profile were derived for this version; re-check
# them (see docker/README.md) when upgrading.
ARG ISOLATE_VERSION=2.7

# ---------------------------------------------------------------------------
# Build the Go service
FROM golang:${GO_VERSION}-trixie AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY src ./src
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/executor ./src

# The fork servers' anchor (see docs/FORK_SERVER.md): a static binary, run
# inside the sandbox, so it must not depend on the box's libraries.
COPY helpers/anchor/anchor.c ./anchor.c
RUN gcc -static -O2 -Wall -Wextra -Werror -o /out/anchor anchor.c

# ---------------------------------------------------------------------------
# Runtime image
FROM debian:trixie-slim
ARG ISOLATE_VERSION

# isolate from its official Debian repository (https://github.com/ioi/isolate).
# This project targets amd64 only. The repository also publishes arm64
# packages, but this image hasn't been built or tested on arm64.
ADD --checksum=sha256:da9e84892eb3918976b024e2df60395a230b1f95ee4dfdf0457cec441fddf353 \
    https://www.ucw.cz/isolate/debian/signing-key.asc /etc/apt/keyrings/isolate.asc
RUN chmod 644 /etc/apt/keyrings/isolate.asc \
    && printf '%s\n' \
        'Types: deb' \
        'URIs: http://www.ucw.cz/isolate/debian/' \
        'Suites: trixie-isolate' \
        'Components: main' \
        'Architectures: amd64' \
        'Signed-By: /etc/apt/keyrings/isolate.asc' \
        > /etc/apt/sources.list.d/isolate.sources

# - python3, python3-pip: the interpreter submissions run with, and pip to
#   install packages system-wide.
# - libgl1, libglib2.0-0t64: runtime libraries needed by opencv-python.
# - ca-certificates: for fetching input files from https:// URIs.
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        isolate=${ISOLATE_VERSION} \
        ca-certificates \
        python3 \
        python3-pip \
        libgl1 \
        libglib2.0-0t64 \
    && rm -rf /var/lib/apt/lists/*

# isolate's sandboxes get the cgroup /isolate of the container's own cgroup
# namespace, which docker/entrypoint.sh sets up (see docker/README.md).
RUN sed -i 's|^cg_root *=.*|cg_root = /sys/fs/cgroup/isolate|' /etc/isolate \
    && grep -qx 'cg_root = /sys/fs/cgroup/isolate' /etc/isolate

# Python packages for submissions, installed into /usr/local so they are
# visible inside the sandbox.
COPY docker/requirements.txt /tmp/requirements.txt
RUN pip install --no-cache-dir --break-system-packages -r /tmp/requirements.txt \
    && rm /tmp/requirements.txt

WORKDIR /opt/executor

# Pre-built matplotlib font cache, copied into every sandbox (see
# PYTHON_MATPLOTLIB_CACHE_DIR). Rebuilt whenever matplotlib changes.
RUN MPLCONFIGDIR=/opt/executor/matplotlib-cache python3 -c "import matplotlib.pyplot"

COPY helpers ./helpers
COPY --from=build /out/executor ./executor
# Under /usr, which isolate makes visible (read-only) inside the sandbox.
COPY --from=build /out/anchor /usr/local/libexec/nextgen-ai-executor/anchor
COPY docker/entrypoint.sh /usr/local/libexec/nextgen-ai-executor/entrypoint

ENV HOST=0.0.0.0 \
    PORT=6173 \
    LOG_LEVEL=WARN \
    ISOLATE_PATH=/usr/bin/isolate \
    ISOLATE_BOXES_ROOT=/var/lib/isolate \
    PYTHON_PATH=/usr/bin/python{version} \
    PYTHON_AVAILABLE_VERSIONS=3.13 \
    PYTHON_MATPLOTLIB_CACHE_DIR=/opt/executor/matplotlib-cache

EXPOSE 6173
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/libexec/nextgen-ai-executor/entrypoint"]
CMD ["/opt/executor/executor"]
