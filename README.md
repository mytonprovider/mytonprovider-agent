# mytonprovider-agent

Check agent for [mytonprovider.org](https://mytonprovider.org): gRPC service (`RunChecks`, `RunStorageRates`, `RequestStorageInfo`) over TLS, ADNL transport to providers, Prometheus metrics and RunChecks summaries for Loki. The coordinator from [mytonprovider-backend](https://github.com/mytonprovider/mytonprovider-backend) calls it. On a server the agent runs with Grafana Alloy next to it, which pushes the agent's logs, metrics and summaries to the monitoring server.

## Run on a server

The server needs Docker with the compose plugin and these files from the repository root: `compose.yaml`, `config.alloy`, `.env.example`. The agent image is published by the `publish` job in `CI` after checks on every push to `master`: `ghcr.io/mytonprovider/mytonprovider-agent:<tag>`, the tag is the first 7 characters of the commit.

```bash
cp .env.example .env
chmod 600 .env
nano .env
mkdir secrets
```

Put `server.crt` and `server.key` (see [TLS](#tls)) into `secrets/` and run `chmod 644` on both: the image runs as user `app`, and a root-owned key with mode `600` fails with `open /run/secrets/server.key: permission denied`, the container restart-loops and the coordinator gets `connection refused`.

```bash
docker compose up -d
docker compose ps
docker compose logs agent --tail 5
```

The agent log shows `agent gRPC server started`, then `RunChecks completed` and `RunStorageRates completed` on requests from the coordinator.

Update: set the new tag in `AGENT_IMAGE` in `.env` and run `docker compose up -d`; it also applies any other change in `.env`, while a plain restart keeps the old environment. A change in `config.alloy` is applied by `docker compose restart alloy`. Alloy finds the agent by the compose project `mytonprovider-agent` set in `compose.yaml`, so do not override it with `-p`.

## Keys

`.env.example` lists every key with an example value.

| Key | Meaning |
|-----|---------|
| `AGENT_IMAGE` | agent image with its tag |
| `AGENT_ID` | agent name: returned in every response and written to the logs and summaries; also the user on the monitoring server |
| `AGENT_LOCATION` | agent location, returned in every response |
| `AGENT_AUTH_TOKEN` | token the coordinator sends; matches `AGENT_AUTH_TOKEN` of mytonprovider-backend |
| `AGENT_TLS_CERT_FILE`, `AGENT_TLS_KEY_FILE` | certificate and key inside the container, `/run/secrets/server.crt` and `/run/secrets/server.key` |
| `AGENT_LISTEN_ADDR`, `AGENT_GRPC_PORT` | gRPC address inside the container, keep `:8443` as `compose.yaml` publishes container port 8443; the host port for it |
| `AGENT_ADNL_PORT` | UDP port for ADNL; keep `16167`, as `compose.yaml` maps it to container port 16167; do not share it with the coordinator on the same host |
| `AGENT_ADNL_KEY` | optional fixed ADNL key seed, 64 hex chars; empty means a new key on every start |
| `AGENT_MAX_CONCURRENT_PROVIDERS`, `AGENT_MAX_CONCURRENT_BAGS`, `AGENT_MAX_CONCURRENT_RATES` | parallel providers, contracts of one provider, and `GetStorageRates` calls |
| `AGENT_PIECE_MIN_BPS`, `AGENT_PIECE_TIMEOUT_CAP_MS` | floor throughput and upper bound for the `GetPiece` timeout |
| `AGENT_TON_CONFIG_URL` | TON global config |
| `MONITORING_URL` | monitoring server, `https://grafana.mytonprovider.org`; a test server has its own |
| `MONITORING_PASSWORD` | password of `AGENT_ID` in `nginx/htpasswd` of [mytongrafana](https://github.com/mytonprovider/mytongrafana) |

`AGENT_METRICS_LISTEN_ADDR` and `AGENT_LOKI_URL` are set in `compose.yaml`: they connect the agent to Alloy.

## Logs, metrics and summaries

Alloy pushes with Basic auth, user `AGENT_ID` and password `MONITORING_PASSWORD`:

- the agent container log, read through the Docker socket, to `MONITORING_URL/loki/api/v1/push`, labels `service` and `agent_id`;
- metrics scraped from `agent:9090` every 15 s, to `MONITORING_URL/prometheus/api/v1/write`, label `agent_id`;
- RunChecks summaries, which the agent pushes to Alloy at `alloy:3100` after each `RunChecks`, to the same Loki with the agent's timestamps.

If the monitoring server is unreachable, metrics wait in the write-ahead log on the `alloy-data` volume for up to 8 hours. Logs and summaries are retried for about 8 minutes, so in a longer outage its earlier part never reaches Loki; the agent log also stays in Docker, `docker compose logs agent`, up to 10 files of 100 MB. A failed summary push never fails `RunChecks`: the agent only logs a warning.

## TLS

The agent needs a TLS certificate and key at startup. Use your own CA, usually on the coordinator host, and issue a certificate per agent with an IP SAN. The IP must match what the coordinator uses in `AGENT_ENDPOINTS`.

CA, once:

```bash
mkdir -p certs/ca
openssl genrsa -out certs/ca/ca.key 4096
openssl req -x509 -new -nodes -key certs/ca/ca.key -sha256 -days 3650 -out certs/ca/ca.crt -subj "/CN=mytonprovider-root-ca"
```

Keep `certs/ca/ca.key` private: never commit it and never copy it to a server. The coordinator's gRPC client trusts `ca.crt`.

Certificate for an agent:

```bash
issue_agent() {
  local name="$1" ip="$2"
  mkdir -p "certs/${name}"
  cat > "certs/${name}/openssl.cnf" <<EOF
[req]
distinguished_name = dn
req_extensions = v3_req
prompt = no
[dn]
CN = ${name}
[v3_req]
subjectAltName = @alt_names
extendedKeyUsage = serverAuth
keyUsage = digitalSignature,keyEncipherment
[alt_names]
IP.1 = ${ip}
EOF
  openssl genrsa -out "certs/${name}/server.key" 2048
  openssl req -new -key "certs/${name}/server.key" -out "certs/${name}/server.csr" -config "certs/${name}/openssl.cnf"
  openssl x509 -req -in "certs/${name}/server.csr" -CA certs/ca/ca.crt -CAkey certs/ca/ca.key -CAcreateserial \
    -out "certs/${name}/server.crt" -days 365 -sha256 -extensions v3_req -extfile "certs/${name}/openssl.cnf"
}
issue_agent agent-eu 203.0.113.10
```

Check the SAN on the server: `openssl x509 -in secrets/server.crt -noout -ext subjectAltName`.

Moving to a new coordinator: put its `server.crt` and `server.key` into `secrets/` with `chmod 644`, set its token in `AGENT_AUTH_TOKEN`, add this agent's IP to `AGENT_ENDPOINTS` on the coordinator, then `docker compose up -d --force-recreate agent`.

## gRPC health

The standard `grpc.health.v1.Health` service runs on the same TLS port and does not require the coordinator's `Authorization: Bearer` header. After startup the service `""` is `SERVING`; on shutdown it turns `NOT_SERVING` before the TON transport closes.

```bash
grpc_health_probe -addr=127.0.0.1:${AGENT_GRPC_PORT:-8443} -tls -tls-no-verify
```

The server enables HTTP/2 keepalive, about one ping per minute to idle clients, so NAT and firewalls drop long-lived connections less often.

## Development

**Prerequisites:** Go 1.26+, [Task](https://taskfile.dev), `grpcurl`, `rg`, `openssl`, `protoc` (for `task proto:gen`).

```bash
# Regenerate protobuf (after editing contracts/proto)
task proto:gen
task proto:check

# Run agent locally with test TLS + token
task run:test
```

In another terminal — gRPC smoke tests (agent must already be running):

```bash
task test:smoke
```

Live checks against real TON data: [tests/grpc/README.md](tests/grpc/README.md).

Build and push the image by hand, as a fallback to `CI`: `docker login ghcr.io`, then `AGENT_IMAGE=ghcr.io/mytonprovider/mytonprovider-agent:<tag> task image:build:push` (or `task image:build` and `task image:push` separately).

## License

Apache-2.0 — see [LICENSE](LICENSE).
