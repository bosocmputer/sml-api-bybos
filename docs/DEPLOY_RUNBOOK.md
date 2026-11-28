# SML API Gateway (`sml-api-bybos`) — Infrastructure & Deploy Runbook

> **Last Verified Against Live Production:** 2026-11-28 (`nextstep-node-2`)
> **Security Rule:** No secrets, database passwords, API keys, or `.env` contents in this file.

---

## 1. Production Deployment Location (`nextstep-node-2`)

| Item | Value |
| --- | --- |
| **Container Name** | `nexflow-sml-api-bybos` |
| **Server Directory** | `/mnt/data/nextstep-node-2/sml-api-bybos-nexflow` |
| **Compose File** | `compose.nexflow-gateway.yml` |
| **Compose Project (`-p`)** | **`nexflow-sml-release`** *(CRITICAL: must pass `-p`, otherwise `docker compose` conflicts with the existing container name)* |
| **Service Name** | `gateway` |
| **GHCR Image** | `ghcr.io/bosocmputer/sml-api-bybos` |
| **CI Workflow** | `.github/workflows/publish-image.yml` (runs `go test ./...` and publishes `:main`, `:<short_sha>`, and `@sha256:...` on push to `main`; skips `docs/**`) |
| **Live Digest (2026-11-28)** | `ghcr.io/bosocmputer/sml-api-bybos@sha256:d140cb6728dad3b769b86b0b852ebbb4725fa30f6c60747fa409f02c20f7b566` (`6f3a5d7`) |

---

## 2. Multi-App Audit Identity Contract (`internal/smlactor`)

This gateway is shared across multiple NextStep applications and writes to SML ERP tables with strict column width limits (verified against SML schema):

| SML Table | Column | Max Length | Written Value |
| --- | --- | --- | --- |
| `<db>_logs.erp_logs` | `user_code` | `VARCHAR(100)` | `<APP>:<actor_email>` / `<APP>:AUTO` / `<APP>` (rune-safe truncated `<= 100`) |
| `<db>_logs.erp_logs` | `computer_name` | `VARCHAR(255)` | `<APP>` |
| `<db>_logs.erp_logs` | `menu_name` | `VARCHAR(255)` | `<APP> - <Thai menu title>` (or native `menu_so_*` on Profile V1 cancel/CN) |
| `<db>.logs` | `user_code` | `VARCHAR(35)` | `<APP>:<actor_email>` truncated `<= 35` runes |
| `<db>.logs` | `computer_name` | `VARCHAR(100)` | `<APP> (<actor_email>)` truncated `<= 100` runes |
| `<db>.ic_trans` / `ap_ar_trans` | `creator_code` / `cashier_code` / `user_request` | `VARCHAR(25)`–`255` | `<APP>` (`<= 25` chars) |

- **Registered `AllowedApps`:** `NEXFLOW` (default), `PAPERLESS`, `KEPTOH`, `ORDERONE`.
- **Legacy Compatibility:** `BILLFLOW` is still accepted on input (mapped to `NEXFLOW` for new log rows) and excluded alongside `AllowedApps` in `internal/handlers/erp_log_status.go` (`paperlessLogFilter`) so API-written rows are never misclassified as manual SML edits.
- **Unregistered `source_app`** (e.g. `ADMIN`, `STAFF01`) is rejected with HTTP `400`.
- **Rollout Order Rule:** Whenever expanding/changing the SML request contract, **deploy `nexflow-sml-api-bybos` FIRST** before deploying client apps (`nexflow-*-backend`).

---

## 3. Deploy Procedure (`root@nextstep-node-2`)

```bash
# 1) On Mac: get latest immutable digest from GHCR
gh api '/users/bosocmputer/packages/container/sml-api-bybos/versions?per_page=3' \
  --jq '.[] | {name, tags: .metadata.container.tags, created_at}'
```

```bash
# 2) On SSH (root@nextstep-node-2): pull, backup, swap digest, recreate in-place
(
  set -e
  NEW_SML="ghcr.io/bosocmputer/sml-api-bybos@sha256:<NEW_DIGEST>"
  docker pull "$NEW_SML"
  cd /mnt/data/nextstep-node-2/sml-api-bybos-nexflow
  cp -p compose.nexflow-gateway.yml "compose.nexflow-gateway.pre-$(date -u +%Y%m%dT%H%M%SZ).yml"
  sed -i "s|ghcr.io/bosocmputer/sml-api-bybos@sha256:[a-f0-9]*|$NEW_SML|" compose.nexflow-gateway.yml
  PROJ="$(docker inspect --format '{{index .Config.Labels "com.docker.compose.project"}}' nexflow-sml-api-bybos)"
  docker compose -p "$PROJ" -f compose.nexflow-gateway.yml up -d --no-deps --no-build gateway
  docker exec nexflow-edge nginx -t && docker exec nexflow-edge nginx -s reload
  sleep 3
  docker inspect --format '{{.Name}} -> {{.Config.Image}} ({{.State.Status}})' nexflow-sml-api-bybos
)
```

### Health Check & Rollback

```bash
# SML readiness check per tenant (run on nextstep-node-2)
for tenant in demo aoy; do
  curl -s --max-time 10 -o /dev/null -w "$tenant SML readiness HTTP %{http_code}\n" \
    -H "x-tenant: $tenant" http://127.0.0.1:8200/health/ready || true
done

# Rollback to a previous compose backup
cd /mnt/data/nextstep-node-2/sml-api-bybos-nexflow
ls -lt compose.nexflow-gateway.pre-*.yml | head -n 5
cp -p compose.nexflow-gateway.pre-<TIMESTAMP>.yml compose.nexflow-gateway.yml
docker compose -p nexflow-sml-release -f compose.nexflow-gateway.yml up -d --no-deps --no-build gateway
docker exec nexflow-edge nginx -t && docker exec nexflow-edge nginx -s reload
```
