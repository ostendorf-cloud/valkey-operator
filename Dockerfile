# The build stage always runs on the build machine and cross compiles, so building the arm64 image
# on an amd64 runner needs no emulation. Nothing runs inside the final stage.
#
# OWNER STEP: both base images below are pinned by tag only. The sandbox that wrote this file
# had no registry access, so no manifest list digest could be resolved. Pin each one with
# `crane digest <image>:<tag>` (the digest of the manifest list, not of one platform), or merge
# the Renovate pin pull request the dockerfile rule in renovate.json opens.
FROM --platform=$BUILDPLATFORM golang:1.27.4 AS build

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY api ./api
COPY cmd ./cmd
COPY internal ./internal

RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/valkey-operator ./cmd/valkey-operator

# distroless static ships a manifest list for linux/amd64 and linux/arm64, among others.
FROM gcr.io/distroless/static:nonroot

COPY --from=build /out/valkey-operator /valkey-operator

# 65532 is the nonroot user of the distroless images. A numeric id lets the kubelet check runAsNonRoot.
USER 65532:65532

ENTRYPOINT ["/valkey-operator"]
