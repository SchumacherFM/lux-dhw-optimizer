# syntax=docker/dockerfile:1
# The build stage always runs on the build host's native platform and
# cross-compiles for the target, so multi-arch builds
# (--platform linux/amd64,linux/arm64) need no QEMU emulation.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27-alpine AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" \
    go build -trimpath -ldflags="-s -w" -o /lux-dhw-optimizer .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /lux-dhw-optimizer /lux-dhw-optimizer
ENV TZ=Europe/Zurich \
    EVCC_URL=http://evcc:7070 \
    STATUS_ADDR=:8080
EXPOSE 8080
# podman stop sends SIGTERM; the program then resets DHW to automatic.
STOPSIGNAL SIGTERM
# Only kept with `podman build --format docker`; the OCI format drops it.
# The Quadlet unit sets HealthCmd itself.
HEALTHCHECK --interval=60s --timeout=5s --start-period=30s CMD ["/lux-dhw-optimizer", "healthcheck"]
ENTRYPOINT ["/lux-dhw-optimizer"]
