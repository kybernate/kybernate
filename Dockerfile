# syntax=docker/dockerfile:1

# The build runs on the target platform, so later cgo code (NVML) builds for
# amd64 and arm64 without a cross toolchain.
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ENV CGO_CFLAGS="-O2 -g -Wno-deprecated-declarations"
ARG VERSION=dev
ARG COMMIT=unknown
RUN go build -trimpath \
      -ldflags "-s -w -X github.com/kybernate/kybernate/internal/version.Version=${VERSION} -X github.com/kybernate/kybernate/internal/version.Commit=${COMMIT}" \
      -o /out/node-agent ./cmd/node-agent
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/kybernate-build ./cmd/kybernate-build
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X github.com/kybernate/kybernate/internal/version.Version=${VERSION} -X github.com/kybernate/kybernate/internal/version.Commit=${COMMIT}" \
      -o /out/kybernate-gateway ./cmd/kybernate-gateway
# The containerd shim is its own module without cgo.
RUN cd shim && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/containerd-shim-kybernate-v2 . \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/kybernate-launch ./cmd/kybernate-launch

# glibc-based, because NVML is loaded at runtime from the driver libraries
# that the NVIDIA container runtime mounts into the container.
FROM gcr.io/distroless/base-debian13:nonroot
COPY --from=build /out/node-agent /out/kybernate-build /out/kybernate-gateway /usr/local/bin/
# Copied to the host by the init container, see --install-shim.
COPY --from=build /out/containerd-shim-kybernate-v2 /out/kybernate-launch /usr/local/bin/
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/node-agent"]
