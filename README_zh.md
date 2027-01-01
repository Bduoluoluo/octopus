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
| `POST` | `/v1/alpha/search` | Codex 独立搜索与网页访问，返回 JSON |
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
- **隐藏日志**默认关闭。开启后，「流量」会隐藏最终由该渠道处理的历史和新请求。关闭后可重新查看仍保留的日志。由其他渠道完成的请求仍显示全部尝试记录。计费、统计和日志清理规则不变，导出含日志的备份时仍会包含隐藏记录。

</details>

更多细节见[模型路由](docs/MODEL_ROUTING.md)和[术语表](docs/TERMINOLOGY.md)。

## Codex 网页搜索

当 Codex 使用 [`web.run`](https://github.com/openai/codex/blob/main/codex-rs/ext/web-search/src/tool.rs) 时，搜索请求会单独发往 `POST /v1/alpha/search`。该接口支持转发网页、论文和图片搜索，以及打开页面、点击链接、页内查找和 PDF 截图。对话本身可以使用 HTTP 或 WebSocket。Responses 内置的 `web_search` 仍通过 `/v1/responses` 处理。

- 在 Octopus 中选择 **OpenAI Responses** 渠道。接入 Sub2API 时，将渠道地址设为其 `https://主机/v1`，将 Codex 的 `base_url` 指向 Octopus 的 `/v1`。若另有反向代理，也要放行 `POST /v1/alpha/search`。
- 沿用直连时能工作的模型名和客户端设置。自定义提供商可在对应的 `[model_providers.<名称>]` 下设置 `supports_standalone_web_search = true`。部分客户端还需要在 `[features]` 下启用实验选项 `standalone_web_search = true`。检查顶层 `web_search` 没有设为 `"disabled"`。论文搜索是否出现在客户端取决于[模型声明的能力](https://github.com/openai/codex/blob/main/codex-rs/ext/web-search/src/extension.rs)。
- Octopus 按密钥权限和模型分组转发，保留 `commands`、`settings`、`input` 和结果引用，跳过聊天参数覆盖及提示词后缀。后续访问优先复用同一搜索会话的渠道和源密钥。上游需要支持独立搜索，单次响应上限为 32 MiB。
- 「流量」中独立调用标记为「网页搜索」。参照 [Sub2API 默认费率](https://github.com/Wei-Shaw/sub2api/blob/main/backend/internal/service/billing_service.go)，每次成功请求本地估算 0.01 美元，一次请求内的多条指令合并计一次。失败不计费，近期对话不重复折算为输入 Token。上游实际收费可能不同。

## Codex 远端压缩

Octopus 仅使用上游原生压缩。客户端可以通过 HTTP 或 WebSocket 向 `/v1/responses` 发送带 `compaction_trigger` 的 V2 请求，也可以调用 `/v1/responses/compact` 获取 JSON 结果。Octopus 通过 HTTP 请求上游，普通对话沿用原有传输设置。

上游不支持压缩或未返回有效压缩项时，Octopus 按已有规则尝试其他源密钥和渠道。全部失败后返回错误。压缩项由上游解释，续聊时请使用能识别该压缩项的上游。

在 OpenAI Response 渠道的 **模型测试 → 远端压缩 · 直测** 中，每个模型只发送一次原生 V2 压缩请求，检查上游是否返回压缩项和完成事件。直测成功仅表示本次压缩有效，续聊能力需要另行确认。

### 长时间等待与 SSE 心跳

| 设置位置 | 配置项 | 默认值 | 含义 |
| --- | --- | --- | --- |
| 设置 → 网络与服务 | SSE 首次心跳延迟 | 0 秒 | 等待流建立或 V2 压缩结果时，多久后发送首次心跳。0 关闭提前心跳。 |
| 设置 → 网络与服务 | SSE 空闲心跳间隔 | 0 秒 | 下游持续空闲多久后发送心跳。0 关闭所有 SSE 心跳。 |
| 设置 → 可靠性 | V2 流式压缩首个有效输出超时 | 0 秒 | 每次上游调用独立计时。0 继承对外分组的首字超时，也适用于 WebSocket 入站的 V2 压缩。 |

如果 HTTP 流式压缩经常在固定时长后断开，可先试 **首次延迟 5 秒、空闲间隔 15 秒**。等待压缩结果时，两项都需要大于 0。心跳不计入首字或 Token 用量。首次心跳会提交 HTTP 200，此后的错误通过 SSE 事件返回。WebSocket 和非流式 JSON 请求不发送 SSE 心跳。

### 如何看压缩日志

在 **流量** 中，压缩请求与普通请求使用同一种日志格式，模型名旁会显示 **压缩** 标记。V2 压缩在校验完整结果后才写回，所以首字时间可能接近总耗时。

## 配置与运维

### 数据与备份

| 文件 | 用途 |
| --- | --- |
| `data/config.json` | 首次启动生成的服务配置。可用 `start --config <路径>` 指定已有配置文件。 |
| `data/data.db` | 默认 SQLite 数据库，保存渠道、路由、密钥、设置和统计等数据。 |
| `data/model-prices.cache` | 最近一次通过校验的模型价表缓存。 |

**旧版升级**　旧渠道的压缩模式设置会被忽略。新版本透传上游压缩项，不再创建或读取 `data/compact.key`。仍依赖本地兼容摘要的会话需要从原始历史重新压缩，或开启新会话。升级前请保留数据备份，方便回滚。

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
| 压缩等待期间下游断开 | 查看[压缩日志](#如何看压缩日志)中的错误和渠道尝试记录，再检查反向代理的空闲超时与响应缓冲。 |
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
| 指定版本示例 | `v2.5.0` | `v2.5.0-alpine` |
| 指定提交 | `sha-<commit>` | `sha-<commit>-alpine` |

预发布标签（例如 `v2.5.0-rc.1`）不会更新 `latest` 或 `latest-alpine`。工作流使用带 `packages: write` 权限的内置 `GITHUB_TOKEN`。首次发布后，请在 GitHub Packages 检查可见性，公开包可匿名拉取。

</details>

## 许可与致谢

Octopus 基于 [xuanli27/octopus](https://github.com/xuanli27/octopus)，项目许可证见 [AGPL-3.0](LICENSE)。协议适配源自 [AxonHub](https://github.com/looplj/axonhub)，详见[协议声明](internal/protocol/NOTICE)和[转换层声明](internal/transformer/NOTICE)。计费规则参考 [Sub2API](https://github.com/Wei-Shaw/sub2api/blob/v0.2.31/backend/internal/service/billing_service.go)，部分旧模型的备用价格来自 [models.dev](https://github.com/sst/models.dev)。
