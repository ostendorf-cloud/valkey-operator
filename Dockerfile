# The build stage always runs on the build machine and cross compiles, so building the arm64 image
# on an amd64 runner needs no emulation. Nothing runs inside the final stage.
#
# Both base images are pinned by the digest of their manifest list, from `crane digest <image>:<tag>`.
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:6db9523eb7ed8157357b9730693b4f860d7b087b22b3beda68c31f222a90f3c4 AS build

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
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=build /out/valkey-operator /valkey-operator

# 65532 is the nonroot user of the distroless images. A numeric id lets the kubelet check runAsNonRoot.
USER 65532:65532

ENTRYPOINT ["/valkey-operator"]
