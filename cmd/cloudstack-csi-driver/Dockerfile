# SPDX-License-Identifier: Apache-2.0
# Licensed under the Apache License, Version 2.0.
# https://www.apache.org/licenses/LICENSE-2.0
FROM --platform=$BUILDPLATFORM golang:1.23-alpine AS builder

ARG TARGETOS
ARG TARGETARCH
ARG LDFLAGS

WORKDIR /workspace

# Copy go mod files
COPY go.mod go.sum ./
RUN go mod download

# Copy source code
COPY . .

# Build
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags "${LDFLAGS}" -o cloudstack-csi-driver ./cmd/cloudstack-csi-driver

FROM alpine:3.21 AS runtime

LABEL \
    org.opencontainers.image.description="CloudStack CSI driver" \
    org.opencontainers.image.source="https://github.com/ablecloud-team/ablestack-kubernetes-csi/"

RUN apk add --no-cache \
    ca-certificates \
    # Provides mkfs.ext2, mkfs.ext3, mkfs.ext4 (used by k8s.io/mount-utils)
    e2fsprogs \
    e2fsprogs-extra \
    # Provides mkfs.xfs
    xfsprogs \
    # blkid, mount and umount are required by k8s.io/mount-utils \
    blkid \
    mount \
    umount \
    nfs-utils \
    cifs-utils \
    open-iscsi \
    nvme-cli \
    # Provides udevadm for device path detection \
    udev

ENTRYPOINT ["/cloudstack-csi-driver"]

# Package the tested executable without recompiling it.
FROM runtime AS release
COPY bin/cloudstack-csi-driver /cloudstack-csi-driver

FROM runtime AS development
COPY --from=builder /workspace/cloudstack-csi-driver /cloudstack-csi-driver
