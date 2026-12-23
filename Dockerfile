FROM golang:1.27.5-alpine3.25 AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG BUILD_VERSION
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X main.buildVersion=${BUILD_VERSION}" -o antistatic-server .

FROM alpine:3.25.1

# The Alpine base includes ca-certificates-bundle for outbound HTTPS.
RUN test -s /etc/ssl/certs/ca-certificates.crt
RUN addgroup -S antistatic && adduser -S -G antistatic antistatic && mkdir -p /data /certs /app/certs && chown antistatic:antistatic /data /certs /app/certs

WORKDIR /app

COPY --from=builder /app/antistatic-server .
RUN apk --no-cache add --virtual .capability-tools libcap-setcap \
    && setcap cap_net_bind_service=ep ./antistatic-server \
    && apk del .capability-tools

USER antistatic
VOLUME ["/data"]

EXPOSE 80 443
EXPOSE 3478/udp

ENTRYPOINT ["./antistatic-server"]
