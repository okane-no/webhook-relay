# webhook-relay

Tiny store-and-forward HTTP relay. Receives inbound webhook deliveries on a public hostname and queues them in memory by per-client session UUID, so an ephemeral client (CI runner, dev laptop) can poll the queue and replay the events locally without needing inbound connectivity.

## Why

Third-party webhook providers (Vipps, Stripe, …) often refuse to deliver to ephemeral tunneling services like `*.trycloudflare.com` or `*.ngrok-free.app`. Owning a stable hostname on your own infrastructure avoids that — and the in-memory poll-and-replay pattern means the client never needs to be reachable from outside.

The signature stays valid across the relay because:

1. The provider signs the URL it was given (including any `?session=<uuid>` query param).
2. The relay stores the raw body, headers, and full path+query verbatim.
3. The client replays the request locally with the exact same body + headers + path. The receiving controller computes the same canonical string-to-sign and the HMAC verifies — as long as it derives the signed URL from `req.originalUrl` and `req.headers.host` (Express defaults).

## API

| Method | Path | Notes |
| --- | --- | --- |
| `POST` | `/{any-path}?session=<uuid>` | Queue the request under `<uuid>`. Headers, body, and full path+query are captured verbatim. |
| `GET` | `/_relay/sessions/<uuid>/events` | Drain queued events. Returns `[]Event` JSON; events are consumed on read. |
| `DELETE` | `/_relay/sessions/<uuid>` | Clear the queue. |
| `GET` | `/_relay/healthz` | Liveness/readiness. |

Event shape:

```json
{
  "method": "POST",
  "path": "/vipps-mobilepay/webhook?session=abc",
  "headers": { "host": "vipps-e2e.example.com", "authorization": "HMAC-SHA256 ..." },
  "body": "<base64-encoded raw body>",
  "receivedAt": "2026-06-16T13:00:00Z"
}
```

## Configuration

| Env | Default | Notes |
| --- | --- | --- |
| `RELAY_ADDR` | `:8080` | Listen address. |
| `RELAY_IDLE_TTL` | `30m` | A session that hasn't been touched in this long is GC'd. |

Sessions are in-memory only — restarting the pod drops all queues. That's fine for the intended use case (per-CI-run sessions).

## Deploy

Image: `ghcr.io/okane-no/webhook-relay:latest`. Manifests for the okane k3s cluster live in [`okane-no/k8s-internal-tools`](https://github.com/okane-no/k8s-internal-tools) under `apps/webhook-relay/`.

## Client example (curl)

```bash
# CI runner generates a session and tells the provider to deliver here:
session=$(uuidgen)
provider_register_webhook "https://webhook-relay.example.com/your/path?session=$session"

# After triggering an event, poll:
curl -s https://webhook-relay.example.com/_relay/sessions/$session/events | jq .
```
