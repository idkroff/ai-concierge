FROM --platform=$BUILDPLATFORM golang:1.26-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS builder
ARG TARGETARCH
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY pkg ./pkg
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /voice_agent ./cmd/voice_agent

FROM alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates tzdata && mkdir -p /var/lib/concierge && chown 10001:10001 /var/lib/concierge
ENV TZ=Europe/Moscow
COPY --from=builder /voice_agent /usr/local/bin/
USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/voice_agent"]
