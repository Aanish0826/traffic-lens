FROM golang:1.22-alpine AS builder
WORKDIR /app

COPY go.mod go.sum* ./
COPY testbackend ./testbackend
RUN CGO_ENABLED=0 GOOS=linux go build -o /testbackend ./testbackend

FROM alpine:3.20
COPY --from=builder /testbackend /usr/local/bin/testbackend

EXPOSE 9001
ENTRYPOINT ["/usr/local/bin/testbackend"]
