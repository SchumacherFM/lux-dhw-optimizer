# syntax=docker/dockerfile:1
FROM docker.io/library/golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /lux-dhw-optimizer .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /lux-dhw-optimizer /lux-dhw-optimizer
ENV TZ=Europe/Zurich \
    EVCC_URL=http://evcc:7070 \
    STATUS_ADDR=:8080
EXPOSE 8080
# podman stop sends SIGTERM; the program then resets DHW to automatic.
STOPSIGNAL SIGTERM
HEALTHCHECK --interval=60s --timeout=5s --start-period=30s CMD ["/lux-dhw-optimizer", "healthcheck"]
ENTRYPOINT ["/lux-dhw-optimizer"]
