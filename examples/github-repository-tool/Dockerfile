# Published framework build with the standalone tool as the build context.
FROM golang:1.27.4-alpine AS builder
RUN apk add --no-cache git ca-certificates
WORKDIR /app
COPY go.mod go.sum ./
ENV GOWORK=off CGO_ENABLED=0 GOOS=linux GONOSUMDB=github.com/truvaagents/truva-g3/*
RUN go mod download && go mod verify
COPY *.go ./
COPY internal/ ./internal/
RUN go build -trimpath -buildvcs=false -ldflags '-w -s' -o github-repository-tool .

FROM alpine:3.23
RUN apk add --no-cache ca-certificates tzdata && \
    addgroup -g 1001 -S appgroup && adduser -u 1001 -S appuser -G appgroup
WORKDIR /app
COPY --from=builder --chown=appuser:appgroup /app/github-repository-tool .
COPY --chown=appuser:appgroup profiles/read-only.json profiles/retail-bot.json profiles/repositories.json ./profiles/
USER appuser
ENV PORT=8394
EXPOSE 8394
ENTRYPOINT ["./github-repository-tool"]
