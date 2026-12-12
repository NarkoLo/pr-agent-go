FROM golang:1.27.5 AS build

WORKDIR /src
ENV CGO_ENABLED=0 \
    GOENV=off \
    GOPROXY=off \
    GOSUMDB=off \
    GOTELEMETRY=off \
    GOTOOLCHAIN=local

COPY go.mod ./
COPY cmd/pr-agent-go/ ./cmd/pr-agent-go/
COPY internal/ ./internal/

RUN --network=none go build -mod=readonly -trimpath -buildvcs=false \
    -ldflags="-s -w" -o /out/pr-agent-go ./cmd/pr-agent-go

FROM scratch

COPY --from=build --chmod=0555 /out/pr-agent-go /pr-agent-go
ENV PR_AGENT_REQUIRE_SOCKETS=1 \
    PR_AGENT_SOCKET_DIR=/run/pr-agent \
    SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt

USER 65532:65532
ENTRYPOINT ["/pr-agent-go"]
