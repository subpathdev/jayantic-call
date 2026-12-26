FROM golang:1.27.4-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /call ./cmd/call

# A static binary plus the CA bundle (the backends and Pocket ID are reached over HTTPS). No shell:
# the chart's probes are HTTP probes on the admin port.
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /call /call
USER 65532:65532
# 8080: the WebSocket (route this one). 9090: /metrics, /healthz, /readyz (never route it).
EXPOSE 8080 9090
ENV CALL_ADDR=:8080 CALL_ADMIN_ADDR=:9090
ENTRYPOINT ["/call"]
