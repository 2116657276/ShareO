FROM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS builder

ARG TARGETARCH
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG ALL_PROXY
ARG NO_PROXY

WORKDIR /src
COPY go.mod go.sum ./
RUN export HTTP_PROXY="$HTTP_PROXY" HTTPS_PROXY="$HTTPS_PROXY" ALL_PROXY="$ALL_PROXY" NO_PROXY="$NO_PROXY" \
    && go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux GOARCH="$TARGETARCH" go build -trimpath -o /out/shareo ./cmd/server

FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S -g 10001 shareo \
    && adduser -S -D -H -u 10001 -G shareo shareo
WORKDIR /app
COPY --from=builder /out/shareo /app/shareo
COPY web /app/web
COPY deploy/config.orbstack.yaml /app/config.yaml

ENV SHAREO_CONFIG=/app/config.yaml
USER 10001:10001
EXPOSE 8080
CMD ["/app/shareo"]
