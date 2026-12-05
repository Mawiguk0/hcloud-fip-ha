# syntax=docker/dockerfile:1

# The build stage runs on the build platform and cross-compiles, so no emulation is needed for arm64.
FROM --platform=$BUILDPLATFORM golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY test ./test
ARG TARGETOS TARGETARCH
ARG VERSION=dev
# PKG selects the program: the agent by default, the Hetzner API mock for the end-to-end tests.
ARG PKG=./cmd/hcloud-fip-ha
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/app "${PKG}"

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/app /hcloud-fip-ha
USER 65532:65532
ENTRYPOINT ["/hcloud-fip-ha"]
