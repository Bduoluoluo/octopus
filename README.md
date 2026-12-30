# Octopus

Route groups allow the same public model name to use different upstream channels. Assign each API key to one route group in Settings. Existing routes and keys are migrated to the undeletable `default` group. Reassign any bound API keys before deleting a custom group, which also deletes its routes.

Each route group has independent auto-group settings: channel matching, projected-channel defaults, missing model creation, and model name normalization. Legacy settings belong to `default`; other groups start with auto-group disabled. Channel sync applies each group's own rules.

LLM API aggregation, protocol conversion, and load balancing.

Runtime protocols: OpenAI Chat Completions, OpenAI Responses and Anthropic Messages. Responses WebSocket and `/v1/responses/compact` remain available. Historical Gemini/Volcengine/Embedding channels remain readable but cannot be created or enabled; independent Images endpoints are removed. Models from those vendors remain usable through the three supported protocols.

Migration source, capability boundaries and validation: [protocol migration](docs/protocol-migration.md).

[简体中文](README_zh.md)

## Remote compaction in v2.3.0

Choose a mode in the OpenAI Responses channel editor or projected channel advanced settings. Octopus accepts Codex `compaction_trigger` items over HTTP or WebSocket on `/v1/responses` and retains the standalone `/v1/responses/compact` endpoint. Compaction uses HTTP upstream. Regular turns keep their configured transport.

| Mode | Behavior |
| --- | --- |
| Auto (default) | Try native compaction first. If the provider explicitly rejects compaction, answers normally or returns a completed empty output, request a summary with the same channel, source key and model. |
| Force native | Use only native compaction with the existing channel and source key failover policy. |
| Force compatibility | Skip the native attempt and summarize via the upstream `/responses` endpoint. |

Auto caches capability per channel, upstream model and endpoint for 24 hours in memory. Restarting the process or changing the upstream URL, keys, custom headers or parameter overrides resets the decision. Authentication, throttling, timeouts and transient failures keep their existing handling. A provider that ignores the trigger may charge for both calls.

Run the direct and compatibility tests in Model test to compare the results. The direct test bypasses the cache, checks native V2 and refreshes the capability record for a saved channel. The compatibility test forces summarization. Both ask the model to recall a random verification code in a follow-up with only the checkpoint for context. Each test uses up to two potentially billable calls per model under one timeout.

### Long compactions and request logs

V2 buffers upstream events and validates the result before writing it downstream so it can safely fall back to a summary. This can put the downstream first token time (`ftut`) close to the total duration. Open a log entry to see headers, first output and completion for each upstream call, plus the first downstream write and its outcome. All times are relative to request start. First output and completion can coincide when the provider sends only a final snapshot. A successful write means the server observed no write error.

- In network settings, configure the first SSE heartbeat delay and the idle interval separately. For example, use 5 seconds and 15 seconds. Both must be positive to send heartbeats while waiting for V2 compaction. An interval of 0 disables all SSE heartbeats. Existing settings are preserved.
- Heartbeats apply only to HTTP streaming. They have their own counter and do not affect first token time or usage. The first heartbeat commits HTTP 200. Later errors arrive as SSE events and the log records the actual compaction path.
- In reliability settings, optionally override the time to first output for each upstream call during streaming V2 compaction, including WebSocket ingress. A value of 0 inherits the public group's first token timeout.

**Deployment**  The first compatible summary creates `data/compact.key`. Persist and back up this file separately from database exports and share it across replicas. Compatible summaries are bound to the original access key and public group name. They must return through Octopus with that same key file. Losing the file or changing the access key or group name makes the checkpoint unreadable. Native checkpoints remain provider-specific. Text summaries may omit details and the source history must fit in a regular model request.

## Requirements

Go 1.25+, Node.js 22, pnpm 11.1.2.

```powershell
npm.cmd install -g pnpm@11.1.2
git clone https://github.com/Bduoluoluo/octopus.git
cd octopus
```

## Local Development

Use two terminals.

Frontend:

```powershell
cd web
pnpm.cmd install --frozen-lockfile
$env:NEXT_PUBLIC_API_BASE_URL = "http://127.0.0.1:8080"
pnpm.cmd dev
```

Backend, from the repository root:

```powershell
$env:OCTOPUS_SERVER_HOST = "127.0.0.1"
$env:OCTOPUS_DEBUG = "true"
go run main.go start
```

Open <http://localhost:3000>. Port 8080 is the backend API and serves the bundled frontend, not the live development frontend.

Linux/macOS: replace `pnpm.cmd` with `pnpm`, and use `NEXT_PUBLIC_API_BASE_URL=http://127.0.0.1:8080 pnpm dev` for the frontend and `OCTOPUS_SERVER_HOST=127.0.0.1 OCTOPUS_DEBUG=true go run main.go start` for the backend.

Debug mode allows localhost development origins on port 3000. Configure the CORS allowlist for other ports or HTTPS. Do not enable debug mode in production.

## Build and Run

Stop development services first. Use a fresh terminal in the repository root; run each step only after the previous one succeeds.

Windows PowerShell:

```powershell
cd web
pnpm.cmd install --frozen-lockfile
$env:NEXT_PUBLIC_API_BASE_URL = "."
pnpm.cmd build
cd ..
if (Test-Path static/out) { Remove-Item -LiteralPath static/out -Recurse -Force }
Copy-Item -LiteralPath web/out -Destination static/out -Recurse
go build -o octopus.exe .
$env:OCTOPUS_DEBUG = "false"
.\octopus.exe start
```

Linux/macOS:

```bash
cd web
pnpm install --frozen-lockfile
NEXT_PUBLIC_API_BASE_URL=. pnpm build
cd ..
rm -rf static/out
cp -R web/out static/out
go build -o octopus .
OCTOPUS_DEBUG=false ./octopus start
```

Replace only `static/out`, never the entire `static` directory. Rebuild both frontend and backend after frontend changes.

Open <http://localhost:8080>. The binary runs independently without Node.js or a separate frontend server.

## Docker

Push a version tag such as `v1.0.1` to publish the matching images to GHCR:

```text
ghcr.io/bduoluoluo/octopus:latest
ghcr.io/bduoluoluo/octopus:latest-alpine
```

The recommended release flow is:

```bash
git add .
git commit -m "Release v1.0.1"
git push origin dev
git tag v1.0.1
git push origin v1.0.1
```

The tag push publishes `v1.0.1` and `v1.0.1-alpine`, and also updates `latest` and `latest-alpine` for stable tags. Prerelease tags such as `v1.0.1-rc.1` do not update `latest`. Ordinary branch pushes do not publish a GHCR image. You can also run `Actions > Publish GHCR > Run workflow` and enter an existing version tag. The first package may be private by default; set its visibility to `Public` in GitHub Packages before pulling without login. The workflow uses the built-in `GITHUB_TOKEN` with `packages: write` permission.

Pull and run the published Debian image:

```bash
docker pull ghcr.io/bduoluoluo/octopus:latest
docker run -d --name octopus -v ./data:/app/data -p 8080:8080 ghcr.io/bduoluoluo/octopus:latest
```

Use `latest-alpine` for Alpine. Release-specific tags are also published as `v1.0.0` and `v1.0.0-alpine`; commit-specific tags use `sha-<commit>` and `sha-<commit>-alpine`.

Build the frontend and Linux binary first, then build the image. Run these commands from a Linux shell, WSL, or Git Bash:

```bash
cd web
pnpm install --frozen-lockfile
NEXT_PUBLIC_API_BASE_URL=. pnpm build
cd ..
rm -rf static/out
cp -R web/out static/out
mkdir -p build/docker/linux/amd64
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o build/docker/linux/amd64/octopus .
docker build --build-arg TARGETPLATFORM=linux/amd64 -f scripts/dockerfiles/Dockerfile.debian -t octopus:local .
```

For ARM64, replace `amd64` with `arm64` in the directory, Go build, and `TARGETPLATFORM` values. Use `Dockerfile.alpine` instead of `Dockerfile.debian` for Alpine. Run the local image with a persistent data volume:

```bash
docker run -d --name octopus -v /path/to/data:/app/data -p 8080:8080 octopus:local
```

The Dockerfile expects the binary at `build/docker/linux/<architecture>/octopus`. A multi-platform Buildx image requires both the amd64 and arm64 binaries to be prepared first.

## Login and Configuration

- Initial credentials: `admin` / `admin`. Change the password immediately.
- Configuration: `data/config.json`, generated on first startup.
- Default database: SQLite at `data/data.db`. Preserve and back up `data/`; start from the same working directory to reuse it.
- Common variables: `OCTOPUS_SERVER_HOST`, `OCTOPUS_SERVER_PORT` (default `8080`), `OCTOPUS_DATABASE_TYPE`, and `OCTOPUS_DATABASE_PATH`.
- In Settings > Data Management, configure log retention and the database size limit. When the limit is exceeded, the oldest half of relay logs is removed.
- Channel editing supports single and batch model tests. These send real upstream requests and may incur charges.
- Forwarding tries the session’s preferred key first, then other available keys in ascending ID order before switching channels. Same-channel retry repeats only keys with retryable failures from the previous round. The round limit includes the first pass. Failover stops once output reaches the client. Model tests still use only the selected key.
- Channel editing > Advanced Settings > Prompt Suffix appends the configured text to the last user message before sending upstream. Spaces and line breaks are preserved; multimodal messages receive a final text block. Model tests and health checks use the suffix too. Leave empty to disable. Requests without user content, tool-output-only requests, and embeddings are skipped. Retries do not accumulate suffixes or carry them across channels.
- Response model names are rewritten to the client's requested name. If the upstream returns a different model from the one sent upstream, new logs show a model mismatch badge with both names. Normal route aliases do not trigger this badge; older logs are not backfilled.
- Custom cache percentage in channel editing is disabled by default. Set minimum and maximum percentages (0–100%); each request uses one random percentage, or a fixed value when the bounds match. Cache reads are rounded down, returned in the client's protocol, and used in local usage and cost statistics. This does not change upstream caching or charges. Existing cache writes are preserved, limiting cache reads to the remaining input. Missing input usage is not fabricated.
- Model tests and group health probes for OpenAI Chat/Responses channels use streaming `/v1/responses` with `hi`, bundled Codex instructions, the selected model, and a default timeout of 10 seconds per request. The upstream must support Responses; other channel protocols are preserved.
- In failover groups, Check stops after the first successful candidate; Full probe continues through the remaining candidates. Both check all candidates in other group modes and respect the channel's skip-health-probe setting.

## Automatic billing and resource limits

- Channels has a dedicated navigation entry. Automatic pricing supersedes manual prices. Background synchronization keeps running with its existing configuration after removal of the scheduling panel.
- Octopus starts with the embedded catalog and the last verified `data/model-prices.cache`. At startup and every ten minutes it checks the [price feed used by Sub2API](https://github.com/Wei-Shaw/model-price-repo). A changed checksum prompts a download. Failed updates leave the last usable prices in place.
- Traffic details show the billed model, service tier and long-context status. Octopus uses upstream usage when available and estimates missing input counts. Requests with no matching price still run and show a zero cost and a missing-price notice. Local estimates can differ from provider invoices.
- `priority` and `fast` use model-specific priority pricing or a multiplier, typically 2× and 2.5× for GPT-5.5. `ultrafast` depends on model and request time. For GPT-6.2 Sol and Astra it is 3× before 08:00 UTC on March 1, 2027 and 6× from then on. `flex` uses the published rate or half price. The final outbound tier sets the ceiling. An explicit upstream downgrade can reduce it. Context thresholds include cache reads and writes and apply to the whole request.
- Traffic defaults to manual refresh. Optional live updates pause while filtering or in a hidden tab. New logs store metadata by default. Settings → Data Management can retain bodies on failure or for every request. Error messages may contain upstream excerpts. Existing logs follow the configured retention policy.
- HTTP Responses replay defaults to an estimated 32 MiB with a 30-minute lifetime or a shorter route lifetime. It evicts the least recently used records first. Set its capacity to 0 to disable local replay. After eviction, expiration or disabling, a continuation can return 409 if the original upstream connection is unavailable. Start a new conversation in that case.
- The in-flight request body budget defaults to 128 MiB. Oversized HTTP requests return 413. Temporary exhaustion returns 503 with a retry hint. Set 0 to disable this limit. Total process memory also includes protocol conversions, connection buffers and database caches.

## License

See [LICENSE](LICENSE). Based on [xuanli27/octopus](https://github.com/xuanli27/octopus); API adaptation derives from [looplj/axonhub](https://github.com/looplj/axonhub), billing rules follow [Sub2API](https://github.com/Wei-Shaw/sub2api/blob/v0.2.31/backend/internal/service/billing_service.go), and some legacy fallback prices come from [models.dev](https://github.com/sst/models.dev).
