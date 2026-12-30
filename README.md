<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="web/public/logo-dark.svg">
    <img src="web/public/logo.svg" width="80" height="80" alt="">
  </picture>
</p>

<h1 align="center">Octopus</h1>

<p align="center">A self-hosted LLM gateway for accessing multiple model providers through one API.</p>

<p align="center">
  <strong>English</strong> · <a href="README_zh.md">简体中文</a>
</p>

[Quick start](#quick-start) · [First request](#first-request) · [API](#client-api) · [Routing](#routes-and-channels) · [Compaction](#codex-remote-compaction) · [Operations](#configuration-and-operations) · [Troubleshooting](#troubleshooting) · [Development](#development-and-builds)

Octopus translates between protocols, balances traffic and handles failover. Keep the same model name in your client while you switch providers, adjust traffic weights or route different access keys to different channels in the dashboard.

Octopus supports **OpenAI Chat Completions, OpenAI Responses and Anthropic Messages**, including Responses over WebSocket and Codex remote compaction. The Go binary includes the dashboard.

## Quick start

Choose one way to start Octopus. The Docker image and compiled binary run without a local Go or Node.js installation.

### Docker

Run this command in the directory where you want to keep your data. It binds the service to localhost and mounts the local `data/` directory into the container.

```sh
docker run -d --name octopus --restart unless-stopped -p 127.0.0.1:8080:8080 -v "${PWD}/data:/app/data" ghcr.io/bduoluoluo/octopus:latest
```

<details>
<summary>Use the repository's Docker Compose file</summary>

The [Compose file](docker-compose.yml) uses the same image and mounts `./data` at `/app/data`. Its default port mapping is `8080:8080`. For local-only access, change the mapping to `127.0.0.1:8080:8080` before starting the service.

```sh
git clone https://github.com/Bduoluoluo/octopus.git
cd octopus
docker compose up -d
docker compose logs --tail 50 octopus
```

To upgrade, back up your data, then run `docker compose pull` followed by `docker compose up -d` in the repository root.

</details>

<details>
<summary>Run a compiled binary</summary>

Start Octopus from the same working directory each time. Run `.\octopus.exe start` in Windows PowerShell or `./octopus start` on Linux or macOS. The service listens on `0.0.0.0:8080` by default. For local-only access, set `OCTOPUS_SERVER_HOST` to `127.0.0.1` before starting it.

To compile your own binary, see [Development and builds](#development-and-builds).

</details>

### First sign-in

Open <http://127.0.0.1:8080> and sign in with username `admin` and password `admin`. **Change the password before allowing remote access.**

On first startup, Octopus creates `data/config.json` and uses SQLite at `data/data.db` by default. Keep the entire [`data/` directory](#data-and-backups) when upgrading, migrating or replacing a container.

## First request

This example uses a provider that supports OpenAI Responses. Once configured, your client needs only the Octopus address, an access key and the public model name `demo`.

| Step | In the dashboard |
| --- | --- |
| 1. Add a channel | Open **Channels** and create an enabled `OpenAI Response` channel. Enter the provider's base URL (for example, `https://provider.example/v1`) and **source key**. Select an available model. |
| 2. Create a route | Under **Routes**, select the `default` route group. Create a **public group** named `demo`, add the channel and upstream model from step 1, then save. |
| 3. Create an access key | Under **Settings → API Keys**, create an enabled **access key** (`sk-octopus-…`) bound to `default`. If you use a model allowlist, include `demo`. |

Set the `OCTOPUS_API_KEY` environment variable in your client terminal to the new access key. This Bash example lists visible models, then makes a potentially billable request to the provider.

```bash
base=http://127.0.0.1:8080/v1
curl -sS "$base/models" -H "Authorization: Bearer $OCTOPUS_API_KEY"

curl -sS "$base/responses" \
  -H "Authorization: Bearer $OCTOPUS_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"demo","input":"Reply with OK.","stream":false}'
```

<details>
<summary>Windows PowerShell example</summary>

```powershell
$base = "http://127.0.0.1:8080/v1"
$headers = @{ Authorization = "Bearer $env:OCTOPUS_API_KEY" }
(Invoke-RestMethod -Uri "$base/models" -Headers $headers).data

$body = '{"model":"demo","input":"Reply with OK.","stream":false}'
Invoke-RestMethod -Method Post -Uri "$base/responses" -Headers $headers -ContentType "application/json" -Body $body
```

</details>

Look for an entry with `id` set to `demo` in the first response's `data` array. The second request should return a model reply. Open **Traffic** to see which channel and model handled it, how long it took and how many tokens it used.

## Client API

Set the base URL of an OpenAI-compatible client to `http://127.0.0.1:8080/v1`. The table shows full paths. If your client appends `/v1` automatically, supply only the server root.

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/v1/models` | List models permitted by the access key's route group and model rules |
| `POST` | `/v1/chat/completions` | OpenAI Chat Completions |
| `POST` | `/v1/responses` | OpenAI Responses, including streaming and `compaction_trigger` |
| `GET` | `/v1/responses` | Upgrade to a Responses WebSocket connection |
| `POST` | `/v1/responses/compact` | Standalone compaction with a JSON response |
| `POST` | `/v1/messages` | Anthropic Messages |

Use `Authorization: Bearer <access-key>` for OpenAI requests and `x-api-key: <access-key>` for Anthropic requests. Send JSON for POST requests. Both formats use an Octopus access key. Keep the provider's source key in the channel configuration.

Existing Gemini, Volcengine and Embedding channels remain visible. Creating or enabling those channel types is disabled. Standalone Images endpoints have been removed. You can still access a provider's models if the provider exposes a supported protocol. See the [protocol migration notes](docs/protocol-migration.md).

## Routes and channels

**The access key selects a route group. The request's `model` selects a public group within it.** For example, development and production route groups can each expose `demo` and send traffic to different providers. Switch access keys to switch route groups.

| Object | Purpose |
| --- | --- |
| Route group | An independent set of model routes and auto-grouping rules. Each access key belongs to one route group. |
| Public group | The model name clients request. Each member pairs a channel with an upstream model. Choose round robin, random, failover or weighted routing. |
| Channel | A provider protocol, base URL, source keys and models. Create one manually or sync a site account to generate projected channels. |

Existing routes and keys migrate to the permanent `default` route group. Deleting a custom route group also deletes its routes. Reassign its access keys first.

### Selection and retries

1. Octopus selects a channel using the public group's policy and session preferences. It tries the session's preferred source key first.
2. If the key fails, Octopus tries the remaining available keys on that channel in ascending ID order before switching channels.
3. With **Same-Channel Retry** enabled, later rounds revisit only keys with retryable failures in the previous round, such as rate limits, server errors or connection failures. The round limit includes the initial pass. Failover stops once Octopus writes response content. SSE heartbeats do not count as content.

<details>
<summary>Auto-grouping, model tests and advanced channel settings</summary>

- **Auto-grouping** settings are independent for each route group. They cover channel matching, defaults for projected channels, creating missing groups on exact matches and model name normalization. Existing settings migrate to `default`. New route groups start with auto-grouping off. Sync applies each group's rules. Turning off auto-grouping keeps existing members.
- **Model tests** run individually or in batches and use only the selected source key. Standard tests and group probes for OpenAI Chat and Responses channels stream from `/v1/responses` using `hi` and bundled Codex instructions. The default timeout is 10 seconds. Anthropic channels use Messages. Tests and probes make real requests and may incur charges.
- Enable **group health checks** in **Settings → Reliability**. In failover mode, **Run** stops at the first successful candidate and **Full Probe** continues through the rest. Other modes check all candidates. Both respect each channel's skip setting.
- **Prompt Suffix** appends text to the last user message, preserving whitespace. Multimodal messages get a final text block. Tests and probes also use the suffix. Leave it empty to disable it. Octopus skips it for requests without user messages or with only tool results. Retries apply it once, and each channel uses its own suffix.
- **Custom cache percentage** is off by default. Choose a range from 0–100% for a random percentage per request, or set equal bounds for a fixed value. Cache reads round down and can use only the input remaining after cache writes. Missing input counts stay missing. This changes client-visible usage and local cost estimates while leaving upstream caching and charges unchanged.

</details>

See the [routing guide](docs/MODEL_ROUTING.md) and [glossary](docs/TERMINOLOGY.md) for more detail. Both are in Chinese.

## Codex remote compaction

Choose a mode in the **OpenAI Response channel editor** or the **advanced settings for a projected channel**. Octopus accepts V2 compaction over HTTP or WebSocket at `/v1/responses` and standalone requests at `/v1/responses/compact`. Compaction uses HTTP upstream. Regular turns keep their configured transport.

| Mode | Behavior |
| --- | --- |
| Automatic (default) | Try native compaction first. If the provider explicitly rejects the operation, replies normally or returns a completed empty output, generate a summary using the same channel, source key and model. |
| Force native | Use native compaction only, with the existing key and channel failover policy. |
| Force compatibility | Skip the native attempt and request a text summary from the provider's `/responses` endpoint. |

Automatic mode caches capability decisions for 24 hours per channel, upstream model and endpoint. A restart or changes to the upstream URL, source keys, custom headers or parameter overrides reset the decision. Authentication failures, rate limits, timeouts and transient errors do not trigger a summary fallback. A fallback can result in two billable calls.

In **Model Test**, **Compact · Direct** bypasses the cache and refreshes the saved channel's native V2 capability record. **Compact · Compatible** forces summarization. Both send a follow-up with only the checkpoint for context and ask the model to recall a random verification code. Each test makes up to two requests per model under one timeout.

### Long waits and SSE heartbeats

| Settings section | Option | Default | Effect |
| --- | --- | --- | --- |
| Network & Service | First SSE heartbeat delay | 0 s | Time to the first heartbeat while waiting for a stream or V2 result. Zero disables early heartbeats. |
| Network & Service | Idle SSE heartbeat interval | 0 s | Time the downstream connection can stay idle before a heartbeat. Zero disables all SSE heartbeats. |
| Reliability | Streaming V2 first output timeout | 0 s | Applies to each upstream call, including WebSocket ingress. Zero inherits the public group's first token timeout. |

If HTTP streaming compactions disconnect after a consistent wait, try a **5-second first delay and a 15-second idle interval**. Both must be positive to send heartbeats while waiting for compaction. Heartbeats do not count toward first token time or token usage. The first heartbeat commits HTTP 200, so later errors arrive as SSE events. WebSocket and non-streaming JSON clients do not receive SSE heartbeats.

### Reading a compaction log

Open a compaction entry in **Traffic**. Compare the HTTP status, headers, first output and completion time of each native or summary call with the first downstream write, heartbeat count and failure stage. All timestamps are relative to the start of the same request.

V2 buffers upstream events and validates the complete result before writing it downstream so it can fall back to a summary. This can put downstream first token time (`ftut`) close to total duration. If the provider sends only a final snapshot, upstream first output and completion can also coincide. “Server write complete” means the write and flush reported no error. Check the client logs to confirm parsing.

## Configuration and operations

### Data and backups

| File | Purpose |
| --- | --- |
| `data/config.json` | Service configuration created on first startup. Use `start --config <path>` to select an existing file. |
| `data/data.db` | Default SQLite database for channels, routes, keys, settings and statistics |
| `data/compact.key` | Key created with the first compatible summary. Database exports omit this file. |
| `data/model-prices.cache` | Last verified pricing catalog |

**Compatible summaries require the original `compact.key`, access key and public group name.** Share the same key file across replicas. Losing the file or changing the access key or group name makes existing summaries unreadable. Native checkpoints remain provider-specific. Text summaries may lose details, and the source history must fit in a regular request.

Keep the same working directory across restarts. For SQLite, stop Octopus and back up the entire `data/` directory. Back up an external database separately.

### Environment variables

| Variable | Default | Purpose |
| --- | --- | --- |
| `OCTOPUS_SERVER_HOST` | `0.0.0.0` | Listen address |
| `OCTOPUS_SERVER_PORT` | `8080` | Shared dashboard and API port |
| `OCTOPUS_DATABASE_TYPE` | `sqlite` | Accepts `sqlite`, `mysql`, `postgres` and `postgresql` |
| `OCTOPUS_DATABASE_PATH` | `data/data.db` | SQLite file path or external database connection string |
| `OCTOPUS_DEBUG` | Off | Set to `true` for development. Keep disabled in production. |

### Logs, resource limits and costs

**Traffic** defaults to manual refresh. Optional live updates pause when you filter logs or switch to a background tab. Configure the following options under **Settings → Data Management**.

| Option | Default | Behavior |
| --- | --- | --- |
| Log content | Metadata only | Save bodies on failure or for every request. Changes apply to new logs. Errors may contain upstream excerpts. |
| Log retention | 7 days | The default SQLite size limit is 1024 MiB. When exceeded, Octopus removes the oldest half of relay logs and keeps channels, keys and statistics. |
| HTTP Responses replay | 32 MiB, 30 minutes | Evicts the least recently used records first. A shorter route lifetime takes precedence. Set capacity to 0 to disable local replay. |
| In-flight request body budget | 128 MiB | Limits the combined size of raw requests in progress. Zero disables the limit. Protocol conversion, connections and database caches use additional memory. |

<details>
<summary>How Octopus estimates costs</summary>

- Octopus loads the bundled price catalog and verified local cache. It checks the [remote catalog](https://github.com/Wei-Shaw/model-price-repo) at startup and every 10 minutes. A changed checksum triggers a download. Failed updates leave the last usable prices in place. Legacy manual prices are retired. Background sync continues on its configured schedule.
- **Traffic** shows the billing model, service tier and long-context status. Octopus uses provider-reported usage and estimates missing input counts. Requests without a matching price still run and display a zero cost with a missing-price notice.
- The final outbound tier sets the ceiling. An explicit upstream downgrade can reduce it. Context length includes cache reads and writes. Long-context rates apply to the whole request once it meets the model's threshold.
- `priority` and `fast` use priority prices or a model multiplier, typically 2× and 2.5× for GPT-5.5. `flex` uses a dedicated price or half price.
- `ultrafast` depends on the model and request time. For example, Octopus estimates GPT-6.2 Sol and Astra at 3× before 08:00 UTC on March 1, 2027 and 6× from then on. See the [billing implementation](internal/price/billing.go) for exact rules. Provider invoices determine actual charges.

</details>

## Troubleshooting

| Symptom | What to check |
| --- | --- |
| Listing models returns `401` | Check that you sent an Octopus access key (`sk-octopus-…`). Verify that the key is enabled, unexpired and within its cost limit. |
| Empty model list or model not found | Check the key's route group, model access rules and the spelling of the public group name in `model`. |
| A listed model fails to respond | Confirm that the public group has an enabled channel, an active source key and an available model. Built-in OpenAI probes also require Responses support. |
| Model mismatch badge | Hover to compare the model sent upstream with the model the provider returned. A normal route alias does not trigger the badge. The client receives the requested name. Earlier logs are unchanged. |
| Disconnection during compaction | Review the [failure stage and heartbeat count](#reading-a-compaction-log), then check reverse proxy idle timeouts and response buffering. A downstream disconnect can come from the proxy. |
| Continuation returns `409` | Local replay may have expired, been evicted or been disabled. Start a new conversation if the original upstream session is also unavailable. |
| HTTP `429` | Check the access key's requests-per-minute limit and upstream rate limits. Follow `Retry-After` when present. |
| HTTP `413` or `503` | A single request over the body budget returns `413`. For `503` with a busy body budget, follow `Retry-After`. For other `503` responses, check available channels and provider status. |

## Development and builds

Source builds require **Go 1.25+, Node.js 22 and pnpm 11.1.2**. Install the pinned package manager with `npm install -g pnpm@11.1.2`. Start each section from the repository root. Windows PowerShell users can use `npm.cmd` and `pnpm.cmd`.

```sh
git clone https://github.com/Bduoluoluo/octopus.git
cd octopus
```

Open <http://localhost:3000> for the live development UI. Port `8080` serves the API and the embedded static UI. Debug mode permits requests from `http://localhost:3000` and `http://127.0.0.1:3000`. Add other ports or HTTPS origins to the CORS allowlist.

<details>
<summary>Local development on Windows PowerShell</summary>

Start the backend in the first terminal.

```powershell
$env:OCTOPUS_SERVER_HOST = "127.0.0.1"
$env:OCTOPUS_DEBUG = "true"
go run . start
```

Start the frontend in the second terminal.

```powershell
Set-Location web
pnpm.cmd install --frozen-lockfile
$env:NEXT_PUBLIC_API_BASE_URL = "http://127.0.0.1:8080"
pnpm.cmd dev
```

</details>

<details>
<summary>Local development on Linux or macOS</summary>

Start the backend in the first terminal.

```bash
OCTOPUS_SERVER_HOST=127.0.0.1 OCTOPUS_DEBUG=true go run . start
```

Start the frontend in the second terminal.

```bash
cd web
pnpm install --frozen-lockfile
NEXT_PUBLIC_API_BASE_URL=http://127.0.0.1:8080 pnpm dev
```

</details>

<details>
<summary>Build a standalone binary with the dashboard</summary>

Stop development servers and run each step in order in a fresh terminal. The frontend exports to `web/out/`. Go embeds the files in `static/out/` at compile time. Repeat both steps after frontend changes. For a clean rebuild, clear old generated assets under `static/out/` and keep `.keep` and `static/static.go`.

**Windows PowerShell**

```powershell
Set-Location web
pnpm.cmd install --frozen-lockfile
$env:NEXT_PUBLIC_API_BASE_URL = "."
pnpm.cmd build
Set-Location ..
Copy-Item -Path .\web\out\* -Destination .\static\out -Recurse -Force
go build -mod=readonly -o octopus.exe .
$env:OCTOPUS_DEBUG = "false"
.\octopus.exe start
```

**Linux / macOS**

```bash
cd web
pnpm install --frozen-lockfile
NEXT_PUBLIC_API_BASE_URL=. pnpm build
cd ..
cp -R web/out/. static/out/
go build -mod=readonly -o octopus .
OCTOPUS_DEBUG=false ./octopus start
```

</details>

<details>
<summary>Build a local Docker image</summary>

First build the frontend and copy it to `static/out/` as shown above. Run these commands in Linux, WSL or Git Bash.

```bash
arch=amd64
mkdir -p "build/docker/linux/$arch"
GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -mod=readonly -o "build/docker/linux/$arch/octopus" .
docker build --platform "linux/$arch" --build-arg TARGETPLATFORM="linux/$arch" \
  -f scripts/dockerfiles/Dockerfile.debian -t octopus:local .
```

Set `arch=arm64` for ARM64. For Alpine, use [Dockerfile.alpine](scripts/dockerfiles/Dockerfile.alpine). A multi-platform build needs binaries in both `build/docker/linux/amd64/octopus` and `build/docker/linux/arm64/octopus`. To run the image, replace the image name in [Quick start](#quick-start) with `octopus:local`.

</details>

<details>
<summary>Pre-commit checks and image publishing</summary>

After installing frontend dependencies, run these checks and review the [contributing guide](CONTRIBUTING.md).

```sh
go test -mod=readonly ./...
go vet ./...
cd web
pnpm exec tsc --noEmit
pnpm lint
```

The [Publish GHCR workflow](.github/workflows/publish-ghcr.yml) builds Debian and Alpine images for `linux/amd64` and `linux/arm64` when you push a version tag. Ordinary branch pushes do not publish images. Under **Actions → Publish GHCR → Run workflow**, you can select an existing tag and choose whether to update the stable tags.

| Image tag | Debian | Alpine |
| --- | --- | --- |
| Latest stable | `latest` | `latest-alpine` |
| Example version | `v2.4.0` | `v2.4.0-alpine` |
| Specific commit | `sha-<commit>` | `sha-<commit>-alpine` |

Prereleases such as `v2.4.0-rc.1` leave `latest` and `latest-alpine` unchanged. The workflow uses the built-in `GITHUB_TOKEN` with `packages: write` permission. Check visibility in GitHub Packages after the first publication. Public packages allow anonymous pulls.

</details>

## License and credits

Octopus builds on [xuanli27/octopus](https://github.com/xuanli27/octopus). See the project's [AGPL-3.0 license](LICENSE). Protocol adapters derive from [AxonHub](https://github.com/looplj/axonhub). See the [protocol notice](internal/protocol/NOTICE) and [transformer notice](internal/transformer/NOTICE). Billing rules draw on [Sub2API](https://github.com/Wei-Shaw/sub2api/blob/v0.2.31/backend/internal/service/billing_service.go). Some legacy fallback prices come from [models.dev](https://github.com/sst/models.dev).
