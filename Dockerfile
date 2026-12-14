FROM golang:1.22-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.version=$VERSION" \
    -o /out/esos-webhook-alerter .

FROM alpine:3.21
RUN apk add --no-cache ca-certificates curl tzdata \
    && adduser -D -H -u 1000 alerter
COPY --from=build /out/esos-webhook-alerter /usr/local/bin/esos-webhook-alerter
USER alerter
ENV UPM_CONFIG=/config/config.yaml
ENTRYPOINT ["/usr/local/bin/esos-webhook-alerter"]
