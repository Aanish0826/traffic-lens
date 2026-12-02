FROM node:20-alpine AS dashboard-builder
WORKDIR /app/dashboard
COPY dashboard/package.json dashboard/package-lock.json* ./
RUN npm install
COPY dashboard .
RUN npm run build

FROM golang:1.22-alpine AS builder
WORKDIR /app

COPY go.mod go.sum* ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /trafficlens ./cmd/trafficlens

FROM alpine:3.20
RUN apk add --no-cache ca-certificates
COPY --from=builder /trafficlens /usr/local/bin/trafficlens
COPY --from=dashboard-builder /app/dashboard/dist /srv/dashboard
COPY deploy/trafficlens.yaml /etc/trafficlens/config.yaml

EXPOSE 8080 8081
ENTRYPOINT ["/usr/local/bin/trafficlens", "--config", "/etc/trafficlens/config.yaml", "--dashboard-dir", "/srv/dashboard"]
