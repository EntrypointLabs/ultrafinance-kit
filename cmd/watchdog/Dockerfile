# Builds the watchdog into a distroless image that runs as a non-root user. It needs only the kit, but builds from the
# folder holding the repos like the services do:
#   docker build -f ultrafinance-kit/cmd/watchdog/Dockerfile -t ultrafinance-watchdog .
# GO_VERSION follows the kit's go.mod.

ARG GO_VERSION=1.27.5
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian12:nonroot

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
ARG TARGETARCH
ARG GOTOOLCHAIN=local
ENV GOTOOLCHAIN=${GOTOOLCHAIN} CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH}
WORKDIR /src/ultrafinance-kit
COPY ultrafinance-kit/go.mod ultrafinance-kit/go.sum ./
RUN go mod download
COPY ultrafinance-kit /src/ultrafinance-kit
RUN --mount=type=cache,target=/root/.cache/go-build go build -trimpath -ldflags="-s -w" -o /out/watchdog ./cmd/watchdog

FROM ${RUNTIME_IMAGE}
COPY --from=build /out/watchdog /watchdog
USER 65532:65532
ENTRYPOINT ["/watchdog"]
