<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="web/public/logo-dark.svg">
    <img src="web/public/logo.svg" width="80" height="80" alt="">
  </picture>
</p>

<h1 align="center">Octopus</h1>

<p align="center">自托管的 LLM API 网关，用一个地址接入多个模型服务。</p>

<p align="center">
  <strong>简体中文</strong> · <a href="README.md">English</a>
</p>

[快速开始](#快速开始) · [第一条请求](#第一条请求) · [接口](#客户端接口) · [路由](#路由与渠道) · [远端压缩](#codex-远端压缩) · [运维](#配置与运维) · [排障](#常见问题) · [开发](#开发与构建)

Octopus 在客户端和上游之间处理协议转换、负载均衡和故障转移。你可以让客户端始终请求同一个模型名，在管理面板里更换上游、调整流量权重，或让不同的访问密钥使用不同的渠道。

支持 **OpenAI Chat Completions、OpenAI Responses 和 Anthropic Messages**，也支持 Responses WebSocket 和 Codex 远端上下文压缩。管理面板随 Go 程序一起发布。

## 快速开始

选择一种方式启动即可。使用 Docker 镜像或已编译的程序时，无需安装 Go 和 Node.js。

### Docker

在准备存放数据的目录中执行。下面的命令只开放本机端口，并把当前目录下的 `data/` 挂载到容器。

```sh
docker run -d --name octopus --restart unless-stopped -p 127.0.0.1:8080:8080 -v "${PWD}/data:/app/data" ghcr.io/bduoluoluo/octopus:latest
```

<details>
<summary>使用仓库中的 Docker Compose</summary>

[Compose 配置](docker-compose.yml)使用同一个镜像，将 `./data` 挂载到 `/app/data`。默认端口映射为 `8080:8080`。如需仅允许本机访问，先把端口映射改为 `127.0.0.1:8080:8080`。

```sh
git clone https://github.com/Bduoluoluo/octopus.git
cd octopus
docker compose up -d
docker compose logs --tail 50 octopus
```

升级前备份数据，在仓库根目录依次执行 `docker compose pull` 和 `docker compose up -d`。

</details>

<details>
<summary>直接运行可执行文件</summary>

从固定的工作目录启动程序。Windows PowerShell 使用 `.\octopus.exe start`，Linux 或 macOS 使用 `./octopus start`。程序默认监听 `0.0.0.0:8080`，如需仅监听本机，启动前将 `OCTOPUS_SERVER_HOST` 设为 `127.0.0.1`。

需要自行编译时，参见[开发与构建](#开发与构建)。

</details>

### 首次登录

打开 <http://127.0.0.1:8080>，使用初始用户名 `admin` 和密码 `admin` 登录。**请立即修改密码，再对外开放服务。**

首次启动会生成 `data/config.json`，默认使用 SQLite 数据库 `data/data.db`。升级、迁移或替换容器时请保留整个 [`data/` 目录](#数据与备份)。

## 第一条请求

下面以支持 OpenAI Responses 的上游为例。配置完成后，客户端只需要知道 Octopus 的地址、访问密钥和模型名 `demo`。

| 步骤 | 在管理面板中操作 |
| --- | --- |
| 1. 添加渠道 | 进入 **渠道**，新建并启用一个 `OpenAI Response` 渠道。填写上游 Base URL（例如 `https://provider.example/v1`）和上游提供的**源密钥**，选择一个可用模型。 |
| 2. 创建路由 | 进入 **路由**，选择 `default` 路由分组，新建名为 `demo` 的**对外分组**。把上一步的渠道和实际模型加入该分组并保存。 |
| 3. 创建访问密钥 | 进入 **设置 → API 密钥**，新建并启用一把绑定到 `default` 的**访问密钥**（`sk-octopus-…`）。如果设置了模型白名单，请加入 `demo`。 |

在客户端终端中将环境变量 `OCTOPUS_API_KEY` 设为刚创建的访问密钥。下面的 Bash 示例先查询可见模型，再发送一条可能产生费用的上游请求。

```bash
base=http://127.0.0.1:8080/v1
curl -sS "$base/models" -H "Authorization: Bearer $OCTOPUS_API_KEY"

curl -sS "$base/responses" \
  -H "Authorization: Bearer $OCTOPUS_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"demo","input":"Reply with OK.","stream":false}'
```

<details>
<summary>Windows PowerShell 示例</summary>

```powershell
$base = "http://127.0.0.1:8080/v1"
$headers = @{ Authorization = "Bearer $env:OCTOPUS_API_KEY" }
(Invoke-RestMethod -Uri "$base/models" -Headers $headers).data

$body = '{"model":"demo","input":"Reply with OK.","stream":false}'
Invoke-RestMethod -Method Post -Uri "$base/responses" -Headers $headers -ContentType "application/json" -Body $body
```

</details>

如果模型列表中有 `id` 为 `demo` 的记录，说明密钥可以访问这条路由。收到模型回复后，打开 **流量** 查看实际命中的渠道、模型、耗时和用量。

## 客户端接口

OpenAI 兼容客户端的 Base URL 可填 `http://127.0.0.1:8080/v1`。下面列出完整路径。如果客户端自动添加 `/v1`，在地址中只填写服务根地址。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| `GET` | `/v1/models` | 列出访问密钥所属路由分组内、符合密钥访问规则的模型 |
| `POST` | `/v1/chat/completions` | OpenAI Chat Completions |
| `POST` | `/v1/responses` | OpenAI Responses，支持流式输出和 `compaction_trigger` |
| `GET` | `/v1/responses` | 升级为 Responses WebSocket 连接 |
| `POST` | `/v1/responses/compact` | 独立上下文压缩，返回 JSON |
| `POST` | `/v1/messages` | Anthropic Messages |

OpenAI 格式使用 `Authorization: Bearer <访问密钥>`，Anthropic 格式使用 `x-api-key: <访问密钥>`。POST 请求发送 JSON。两种格式都使用 Octopus 签发的访问密钥，源密钥只配置在上游渠道中。

旧版 Gemini、火山引擎和 Embedding 渠道可查看，已停止新建和启用。独立 Images 接口已移除。若提供商支持上表中的协议，仍可通过对应渠道接入其模型。详见[协议迁移记录](docs/protocol-migration.md)。

## 路由与渠道

**访问密钥决定使用哪套路由，`model` 决定这套路由中的对外分组。** 例如，开发和生产两个路由分组都可以提供 `demo`，各自指向不同上游。更换访问密钥即可切换到对应的路由分组。

| 对象 | 作用 |
| --- | --- |
| 路由分组 | 一套独立的模型路由与自动分组规则。每把访问密钥绑定一个路由分组。 |
| 对外分组 | 客户端填写的模型名。每个成员关联一个渠道和一个实际模型，可按轮询、随机、故障转移或加权策略选择。 |
| 渠道 | 保存上游协议、地址、源密钥和模型。可手动创建，也可由站点账号同步生成投影渠道。 |

旧路由和旧密钥自动归入不可删除的 `default`。删除自建路由分组会同时删除其中的路由，需先把已绑定的访问密钥改绑到其他分组。

### 选路与重试

1. 根据对外分组策略和会话保持设置选择渠道，优先使用会话绑定的源密钥。
2. 该密钥失败时，按 ID 从小到大尝试同渠道的其余可用密钥，再切换渠道。
3. 开启 **同通道重试** 后，后续轮次只重试上一轮遇到限流、服务端错误或连接失败等可重试故障的密钥。最大轮数包含首轮。已写出业务内容后停止切换，SSE 心跳不算业务内容。

<details>
<summary>自动分组、模型测试与渠道高级设置</summary>

- **自动分组**按路由分组独立配置，支持渠道匹配规则、站点投影默认模式、精确匹配时自动建组和模型名归一化。旧配置归入 `default`，新路由分组默认关闭。同步时按各自规则更新，关闭自动分组会保留已有成员。
- **模型测试**支持单个和批量测试，只使用所选源密钥。OpenAI Chat 和 Responses 渠道的普通测试与分组探活都会向 `/v1/responses` 发送流式请求，包含 `hi` 和内置 Codex 指令，默认超时 10 秒。Anthropic 渠道使用 Messages。测试和探活会发出真实请求，可能产生费用。
- **分组健康检查**可在 **设置 → 可靠性** 开启。故障转移模式下，**检查**找到首个可用成员即停止，**完整探活**继续检查其余成员。其他模式均逐项检查，并遵守渠道的「跳过健康检查」设置。
- **Prompt 后缀**追加到最后一条用户消息，保留空格和换行。多模态消息会增加一个文本块。模型测试和探活同样生效。留空关闭，无用户消息或仅含工具结果时跳过。重试不会重复追加，切换渠道后采用新渠道的设置。
- **自定义缓存百分比**默认关闭。可在 0–100% 内设定范围，每次请求取一个随机比例，上下限相同则固定。缓存读取量向下取整，保留已有缓存写入量，缺少输入用量时不生成数值。该设置影响客户端收到的用量和本地费用统计，上游缓存和实际账单保持不变。

</details>

更多细节见[模型路由](docs/MODEL_ROUTING.md)和[术语表](docs/TERMINOLOGY.md)。

## Codex 远端压缩

在 **OpenAI Response 渠道编辑页** 或 **站点渠道高级设置** 中选择远端压缩模式。Octopus 接受通过 HTTP 或 WebSocket 发送到 `/v1/responses` 的 V2 压缩请求，也支持单独调用 `/v1/responses/compact`。压缩统一通过 HTTP 请求上游，普通对话沿用原有传输设置。

| 模式 | 行为 |
| --- | --- |
| 自动（默认） | 优先尝试原生压缩。上游明确不支持、返回普通回复或返回已完成的空输出时，使用同一渠道、源密钥和模型生成摘要。 |
| 强制原生 | 只使用原生压缩，保留源密钥和渠道故障转移。 |
| 强制兼容 | 跳过原生探测，直接通过上游 `/responses` 生成文本摘要。 |

自动模式按渠道、实际模型和接口缓存能力判断 24 小时。重启或更改上游地址、源密钥、自定义请求头或参数覆盖后会重新判断。鉴权失败、限流、超时和临时故障不会触发摘要回退。自动回退可能调用上游两次，两次都可能计费。

在 **模型测试** 中，**远端压缩 · 直测** 会绕过缓存并刷新已保存渠道的原生 V2 能力记录。**远端压缩 · 兼容** 强制使用摘要。两种测试都会只带压缩结果发起下一轮对话，验证模型能否复述随机校验码。每种测试对每个模型最多发起两次请求，共用超时。

### 长时间等待与 SSE 心跳

| 设置位置 | 配置项 | 默认值 | 含义 |
| --- | --- | --- | --- |
| 设置 → 网络与服务 | SSE 首次心跳延迟 | 0 秒 | 等待流建立或 V2 压缩结果时，多久后发送首次心跳。0 关闭提前心跳。 |
| 设置 → 网络与服务 | SSE 空闲心跳间隔 | 0 秒 | 下游持续空闲多久后发送心跳。0 关闭所有 SSE 心跳。 |
| 设置 → 可靠性 | V2 流式压缩首个有效输出超时 | 0 秒 | 每次上游调用独立计时。0 继承对外分组的首字超时，也适用于 WebSocket 入站的 V2 压缩。 |

如果 HTTP 流式压缩经常在固定时长后断开，可先试 **首次延迟 5 秒、空闲间隔 15 秒**。等待压缩结果时，两项都需要大于 0。心跳不计入首字或 Token 用量。首次心跳会提交 HTTP 200，此后的错误通过 SSE 事件返回。WebSocket 和非流式 JSON 请求不发送 SSE 心跳。

### 如何看压缩日志

打开 **流量 → 压缩请求详情**，按调用查看原生压缩和兼容摘要的 HTTP 状态、响应头、首次输出和完成时间，再对照下游首次写入、心跳次数及失败阶段。各时间点均从本次请求开始计算。

V2 会先缓存上游事件，校验完整结果后再写回，以便在必要时回退到摘要。因此下游首字时间（`ftut`）可能接近总耗时。若上游只返回最终结果，上游首次输出也会与完成时间重合。「服务端已写完」表示写入和刷新没有报告错误，客户端是否解析成功仍需查看客户端日志。

## 配置与运维

### 数据与备份

| 文件 | 用途 |
| --- | --- |
| `data/config.json` | 首次启动生成的服务配置。可用 `start --config <路径>` 指定已有配置文件。 |
| `data/data.db` | 默认 SQLite 数据库，保存渠道、路由、密钥、设置和统计等数据。 |
| `data/compact.key` | 首次生成兼容摘要时创建的密钥。数据库导出不包含此文件。 |
| `data/model-prices.cache` | 最近一次通过校验的模型价表缓存。 |

**兼容摘要依赖原来的 `compact.key`、访问密钥和对外分组名。** 多个实例需要共享同一份密钥文件。丢失文件或更换访问密钥、对外分组名后，旧摘要无法恢复。原生压缩项由原上游解释。文本摘要可能丢失细节，待压缩的历史也需要能放进普通请求。

本地运行时请保持启动目录一致。使用默认 SQLite 时，可停服后备份整个 `data/` 目录。使用外部数据库时，另行备份该数据库。

### 常用环境变量

| 变量 | 默认值 | 用途 |
| --- | --- | --- |
| `OCTOPUS_SERVER_HOST` | `0.0.0.0` | 服务监听地址 |
| `OCTOPUS_SERVER_PORT` | `8080` | 管理面板和 API 共用端口 |
| `OCTOPUS_DATABASE_TYPE` | `sqlite` | 支持 `sqlite`、`mysql`、`postgres` 和 `postgresql` |
| `OCTOPUS_DATABASE_PATH` | `data/data.db` | SQLite 文件路径或外部数据库连接串 |
| `OCTOPUS_DEBUG` | 关闭 | 设为 `true` 开启开发调试，生产环境请关闭 |

### 日志、资源与费用

**流量**默认手动刷新。开启实时更新后，筛选日志或切换到后台会暂停推送。在 **设置 → 数据管理** 中调整以下选项。

| 项目 | 默认值 | 行为 |
| --- | --- | --- |
| 日志正文 | 仅记录摘要 | 可改为仅失败时或全部保存正文，影响新日志。错误信息仍可能包含上游返回的片段。 |
| 历史日志 | 7 天 | SQLite 数据库上限默认 1024 MiB。超限时清理最旧的一半中继日志，保留渠道、密钥和统计。 |
| HTTP Responses 续接缓存 | 32 MiB，30 分钟 | 优先淘汰最久未用的记录。路由期限更短时取较短值。容量设为 0 关闭本地回放。 |
| 并发请求体预算 | 128 MiB | 限制正在转发的原始请求体总量。0 关闭限制。协议转换、连接和数据库缓存还会占用额外内存。 |

<details>
<summary>本地费用如何计算</summary>

- 服务启动时加载内置价表和有效缓存，启动后及每 10 分钟检查一次[远端价表](https://github.com/Wei-Shaw/model-price-repo)。校验值变化时才下载新表，更新失败时沿用可用价格。旧版手工价格已停用，后台同步仍按已有配置运行。
- **流量**详情列出计费模型、服务档位和长上下文标记。优先采用上游报告的用量，缺少输入用量时才估算。未匹配到价格的请求仍可转发，费用显示为 0 并提示缺少价格。
- 计费档位以上游请求最终发出的档位为上限。上游明确降档时按较低档统计。上下文长度包含缓存读写，达到模型的长上下文条件后按整次请求计算。
- `priority` 和 `fast` 使用优先价或模型倍率，通常为 2 倍，GPT-5.5 为 2.5 倍。`flex` 使用专属价格或半价。
- `ultrafast` 取决于模型和请求时间。例如，Octopus 对 GPT-6.2 Sol 和 Astra 的本地估算在 2027 年 3 月 1 日 08:00 UTC 前按 3 倍计算，此后按 6 倍计算。具体规则见[计费实现](internal/price/billing.go)。实际扣费以上游账单为准。

</details>

## 常见问题

| 现象 | 先检查什么 |
| --- | --- |
| 查询模型返回 `401` | 确认请求使用的是 `sk-octopus-…` 访问密钥，再检查密钥是否启用、过期或已超过费用上限。 |
| 模型列表为空或找不到模型 | 核对访问密钥绑定的路由分组、模型访问规则以及 `model` 是否与对外分组名一致。 |
| 模型能列出，但无法转发 | 检查对外分组是否有已启用的渠道、源密钥和可用模型。OpenAI 渠道的内置探活还要求上游支持 Responses。 |
| 日志显示「模型不一致」 | 悬停查看实际发给上游和上游返回的两个模型名。正常路由别名不会触发此标记，客户端仍收到所请求的名称。旧日志不回填。 |
| 压缩等待期间下游断开 | 查看[压缩日志](#如何看压缩日志)中的失败阶段和心跳次数，再检查反向代理的空闲超时与响应缓冲。下游也可能是代理。 |
| 续接返回 `409` | 本地记录可能已过期、被淘汰或关闭。原上游会话也不可用时，请重新发起对话。 |
| 返回 `429` | 检查访问密钥的每分钟请求上限和上游限流记录。响应带有 `Retry-After` 时，按提示等待后再试。 |
| 返回 `413` 或 `503` | `413` 表示单个请求体超出预算。若 `503` 提示请求体预算暂时耗尽，请按 `Retry-After` 重试。其他 `503` 请检查可用渠道和上游状态。 |

## 开发与构建

源码开发需要 **Go 1.25+、Node.js 22、pnpm 11.1.2**。可用 `npm install -g pnpm@11.1.2` 安装指定版本。以下各节均从仓库根目录开始，Windows PowerShell 中可使用 `npm.cmd` 和 `pnpm.cmd`。

```sh
git clone https://github.com/Bduoluoluo/octopus.git
cd octopus
```

开发时访问 <http://localhost:3000>。端口 `8080` 提供 API 和已嵌入的静态页面。调试模式允许 `http://localhost:3000` 和 `http://127.0.0.1:3000` 跨域访问，其他端口或 HTTPS 来源需加入 CORS 白名单。

<details>
<summary>本地开发 · Windows PowerShell</summary>

终端一启动后端。

```powershell
$env:OCTOPUS_SERVER_HOST = "127.0.0.1"
$env:OCTOPUS_DEBUG = "true"
go run . start
```

终端二启动前端。

```powershell
Set-Location web
pnpm.cmd install --frozen-lockfile
$env:NEXT_PUBLIC_API_BASE_URL = "http://127.0.0.1:8080"
pnpm.cmd dev
```

</details>

<details>
<summary>本地开发 · Linux / macOS</summary>

终端一启动后端。

```bash
OCTOPUS_SERVER_HOST=127.0.0.1 OCTOPUS_DEBUG=true go run . start
```

终端二启动前端。

```bash
cd web
pnpm install --frozen-lockfile
NEXT_PUBLIC_API_BASE_URL=http://127.0.0.1:8080 pnpm dev
```

</details>

<details>
<summary>构建带管理面板的可执行文件</summary>

停止开发服务，在新终端中按顺序执行。前端导出到 `web/out/`，Go 编译时嵌入 `static/out/`。修改前端后需要重新执行这两个步骤。重复构建时可先清理 `static/out/` 中旧的生成文件，保留 `.keep` 和 `static/static.go`。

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
<summary>本地构建 Docker 镜像</summary>

先按上一节构建前端并复制到 `static/out/`。在 Linux、WSL 或 Git Bash 中执行以下命令。

```bash
arch=amd64
mkdir -p "build/docker/linux/$arch"
GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -mod=readonly -o "build/docker/linux/$arch/octopus" .
docker build --platform "linux/$arch" --build-arg TARGETPLATFORM="linux/$arch" \
  -f scripts/dockerfiles/Dockerfile.debian -t octopus:local .
```

构建 ARM64 时将 `arch` 改为 `arm64`。Alpine 镜像使用 [Dockerfile.alpine](scripts/dockerfiles/Dockerfile.alpine)。多平台构建需分别准备 `build/docker/linux/amd64/octopus` 和 `build/docker/linux/arm64/octopus`。运行时将[快速开始](#快速开始)中的镜像名换成 `octopus:local`。

</details>

<details>
<summary>提交前检查与镜像发布</summary>

安装前端依赖后执行以下检查。提交前请阅读[贡献指南](CONTRIBUTING.md)。

```sh
go test -mod=readonly ./...
go vet ./...
cd web
pnpm exec tsc --noEmit
pnpm lint
```

[Publish GHCR 工作流](.github/workflows/publish-ghcr.yml)在推送版本标签时构建 Debian 和 Alpine 的 `linux/amd64`、`linux/arm64` 镜像。普通分支推送不会发布镜像。也可在 **Actions → Publish GHCR → Run workflow** 中指定已有标签，并选择是否更新稳定版标签。

| 镜像标签 | Debian | Alpine |
| --- | --- | --- |
| 最新稳定版 | `latest` | `latest-alpine` |
| 指定版本示例 | `v2.4.0` | `v2.4.0-alpine` |
| 指定提交 | `sha-<commit>` | `sha-<commit>-alpine` |

预发布标签（例如 `v2.4.0-rc.1`）不会更新 `latest` 或 `latest-alpine`。工作流使用带 `packages: write` 权限的内置 `GITHUB_TOKEN`。首次发布后，请在 GitHub Packages 检查可见性，公开包可匿名拉取。

</details>

## 许可与致谢

Octopus 基于 [xuanli27/octopus](https://github.com/xuanli27/octopus)，项目许可证见 [AGPL-3.0](LICENSE)。协议适配源自 [AxonHub](https://github.com/looplj/axonhub)，详见[协议声明](internal/protocol/NOTICE)和[转换层声明](internal/transformer/NOTICE)。计费规则参考 [Sub2API](https://github.com/Wei-Shaw/sub2api/blob/v0.2.31/backend/internal/service/billing_service.go)，部分旧模型的备用价格来自 [models.dev](https://github.com/sst/models.dev)。
