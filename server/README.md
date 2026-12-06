# Personal Drive server

The current M1 build exposes an administrator dashboard at `/` and an HTTPS liveness endpoint at `/healthz`. The dashboard displays the server identity and current administrator in English or Russian.

## Run with Docker Compose

Build the image from the repository root and provision the first administrator. This example uses Bash to read the password without echoing it and sends it to the container on standard input.

```bash
docker compose -f deployment/compose.yaml build
read -rsp 'Administrator password: ' admin_password
printf '\n'
printf '%s\n' "$admin_password" | docker compose -f deployment/compose.yaml run --rm -T server /config/server.yaml create-admin admin
unset admin_password
docker compose -f deployment/compose.yaml run --rm -T server /config/server.yaml export-ca > personal-drive-ca.pem
docker compose -f deployment/compose.yaml up -d
```

Compose publishes port 8443 on loopback. Auto TLS issues a certificate for `localhost`, `127.0.0.1`, and `::1`. Trust the exported public CA in your browser before opening `https://127.0.0.1:8443/`. Obtain that CA from the local Compose command. The browser prompts for administrator credentials over HTTPS. For a CLI health check, use `curl --cacert personal-drive-ca.pem https://127.0.0.1:8443/healthz`.

For a certificate supplied by the operator, add `-f deployment/compose.custom-tls.yaml` after the base Compose file and set `PERSONAL_DRIVE_TLS_DIR` to an absolute path containing `cert.pem` and `key.pem`. Use a hostname covered by that certificate. The container runs as UID 65532 and needs read access to the mounted files.

For reverse-proxy deployment, use `tls.mode: proxy` and configure the backend certificate and key. Configure the proxy to connect over HTTPS and verify the backend certificate and hostname. The backend does not trust forwarded identity headers. Keep the backend port private.

The Compose `system` volume stores the server identity, local CA key, SQLite database, and retained revisions. The `data` volume stores ordinary files. Restrict access to both and preserve them across upgrades. Automatic leaf renewal retains the same CA. The administrator command is one-time and refuses to replace an existing account. See the [M1 identity API](../docs/m1-identity-api.md) for enrollment, device sessions, TOTP, permissions, quotas, and audit. The [M2 storage contract](../docs/m2-storage.md) describes the initial indexing and read interfaces.
