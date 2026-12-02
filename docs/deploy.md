# Deploying Traffic-Lens

Traffic-Lens is designed to run on a single host (such as a small VPS or Fly.io Machine) with the proxy port publicly reachable and the admin/control port restricted behind TLS and authentication.

## Port Exposure Model

| Port | Purpose | Default Bind | Exposure |
|---|---|---|---|
| `8080` | L7 HTTP reverse proxy | `:8080` | Public (or behind your edge TLS terminator) |
| `8081` | Admin API, `/ws`, `/metrics`, and optional dashboard SPA | `127.0.0.1:8081` | **Private / localhost-only** by default; expose externally only behind TLS |

- In `deploy/docker-compose.yml`, the container binds `TRAFFICLENS_ADMIN_ADDR=0.0.0.0:8081` so Docker port mapping works, while the host publishes `"127.0.0.1:8081:8081"` so port `8081` is never exposed on `0.0.0.0`.
- Public read-only endpoints (`GET /api/state`, `GET /api/backends`, `GET /ws`, `GET /metrics`) omit internal backend URLs when called without a valid `Authorization: Bearer <key>` header.

## Placing Caddy (TLS) in Front of Traffic-Lens

Never send `Authorization: Bearer <TRAFFICLENS_ADMIN_KEY>` over plain HTTP on the public internet. Terminate TLS with Caddy (or another TLS reverse proxy) on the same host while keeping Traffic-Lens bound to `127.0.0.1`:

```caddyfile
proxy.example.com {
    reverse_proxy 127.0.0.1:8080
}

dashboard.example.com {
    reverse_proxy 127.0.0.1:8081
}
```

When hosting the dashboard publicly at `https://dashboard.example.com`:
- Unauthenticated visitors see the live diagram, backend IDs, health state, RPS, and latency in **View-Only** mode without seeing internal upstream URLs.
- Operators click **View-Only · Unlock** and paste `TRAFFICLENS_ADMIN_KEY`, which the browser keeps in `sessionStorage` only (cleared when the tab closes) and sends over HTTPS as `Authorization: Bearer <key>`.
- If the dashboard is served from a different origin than `:8081`, configure `TRAFFICLENS_WS_ALLOWED_ORIGINS=https://dashboard.example.com` so the WebSocket origin check accepts your hosted UI while rejecting unknown origins.

## Deploying on a Small VPS

1. Copy `.env.example` to `.env` and generate a strong random admin key (at least 32 random bytes):
   ```bash
   openssl rand -base64 32
   ```
   Set `TRAFFICLENS_ADMIN_KEY` in `.env` (never commit `.env`).
2. Configure `deploy/trafficlens.yaml` (or `TRAFFICLENS_*` env vars) with:
   - Your upstream backend URLs
   - `rate_limit.enabled: true` and `trusted_proxies` set to Caddy's loopback/private IP (e.g. `["127.0.0.1"]`) so `X-Forwarded-For` is honored only from Caddy
3. Run via Docker Compose or systemd using the native binary (`trafficlens --config ... --dashboard-dir ...`).

## Deploying on Fly.io

1. Set the admin key as a Fly secret:
   ```bash
   fly secrets set TRAFFICLENS_ADMIN_KEY="$(openssl rand -base64 32)"
   ```
2. Expose only the proxy HTTP service (`internal_port = 8080`) publicly in `fly.toml` with Fly's edge TLS (`force_https = true`).
3. Reach the admin API (`8081`) either over Fly's private WireGuard network (`fly proxy 8081:8081`) or via a dedicated TLS-terminated hostname if hosting the public view-only dashboard.
4. Set `TRAFFICLENS_TRUSTED_PROXIES` to Fly's edge proxy CIDR or leave empty if relying on `Fly-Client-IP` / direct proxy hops.

## Pre-Launch Security Checklist

- [ ] `TRAFFICLENS_ADMIN_KEY` is generated with >= 32 bytes of randomness and is **not** passed `--insecure-dev`.
- [ ] `.env` is excluded from Git (`.gitignore` includes `.env`).
- [ ] Admin port `8081` is bound to `127.0.0.1` (or reachable only through an HTTPS reverse proxy such as Caddy).
- [ ] `TRAFFICLENS_WS_ALLOWED_ORIGINS` is empty (same-origin only) or pinned to exact `https://` dashboard origins.
- [ ] `rate_limit.enabled` is `true` with `max_buckets` and `idle_ttl` bounded; `trusted_proxies` contains only your actual ingress/TLS proxy IPs (never `0.0.0.0/0`).
- [ ] `log_level` is `info` or `warn` in production to keep hot-path log volume bounded.
- [ ] Unauthenticated `GET /api/state` and `/ws` verified to redact internal backend URLs, and unauthenticated `POST`/`DELETE` verified to return `401 Unauthorized`.
