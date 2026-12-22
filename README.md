# openbot-pool

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) scheduler plugin that picks
which subscription account serves each request, by how much of each account's rate-limit
window is left.

It reads the window headers the upstream already returns (no extra calls):

| Provider | Headers |
|---|---|
| Codex | `X-Codex-{Primary,Secondary}-Used-Percent`, `-Window-Minutes`, `-Reset-At`, `-Reset-After-Seconds` |
| Claude | `Anthropic-Ratelimit-Unified-{5h,7d}-Utilization`, `-Reset` |

## Strategies

- **fillFirst** (default): use the open account whose longest window resets first, and move
  to the next one only near the limit. The buffer is 15% for windows of a day or shorter, 5%
  for longer ones, 10% when the length is unknown. An account within 10 minutes of the best
  reset stays in use, so near-ties do not flip back and forth.
- **spread**: each session gets the account with the largest share, where share = room left /
  (other active sessions + 1). An unread account counts as the mean room of the read candidates,
  or 50. A session moves only when another share is 1.25× larger. Sessions are keyed by the
  `X-Claude-Code-Session-Id`, `session_id`, `Session-Id` or `conversation_id` request header (any letter case), count as active for
  10 minutes and are forgotten after 24 hours.

When no account is open, the least-used one is picked. A `429` benches the account until `Retry-After` (seconds or an HTTP date), or for 5 minutes
without it. A `429` with `turn_rate_limit_exceeded` means one Codex model is at capacity, so it does not bench the account.

## Build

The plugin must be built with the same Go version and target as the host:

```sh
docker run --rm -v "$PWD":/src -w /src golang:1.26-bookworm \
  go build -buildmode=c-shared -o openbot-pool.so .
```

On macOS, build natively with `-o openbot-pool.dylib`.

## Configure

Put the file in the host's plugin directory; the file name is the plugin ID.

```yaml
plugins:
  enabled: true
  dir: ./plugins
  configs:
    openbot-pool:
      enabled: true
      strategy: fillFirst # or spread
```

## Management API

Both routes need the host's management secret.

| Method | Path | Body | Returns |
|---|---|---|---|
| GET | `/v0/management/openbot-pool` | | strategy and per-account windows, usable, current, active sessions |
| PUT | `/v0/management/openbot-pool/strategy` | `{"strategy":"spread"}` | the new strategy |

A strategy set through the API holds until the `strategy` value in the config file changes.
State lives in memory and is rebuilt from the next responses after a restart.

## Deploy

`Dockerfile` builds CLIProxyAPI (`CLIPROXY_VERSION`, default `v8.1.20`) and the plugin with one Go
toolchain; `docker-compose.yaml` runs it with a `/data` volume for the config and signed-in accounts.

| Variable | Use |
|---|---|
| `MANAGEMENT_PASSWORD` | management key for the panel and the management API |
| `CLIPROXY_API_KEY` | client key that agents send |

`/data/config.yaml` is written from `deploy/config.template.yaml` and these variables on every start, so change settings there, not in the panel.

Sign in accounts in the panel at `/management.html`.

## License

MIT. The C ABI glue in `main.go` is adapted from the scheduler example in the CLIProxyAPI
repository, MIT License, Copyright (c) Luis Pater.
