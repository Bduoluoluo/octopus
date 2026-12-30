# Octopus

LLM API 聚合、协议转换和负载均衡服务。

运行协议仅保留 OpenAI Chat Completions、OpenAI Responses 和 Anthropic Messages。Responses WebSocket 与 `/v1/responses/compact` 保留。旧 Gemini/Volcengine/Embedding 渠道仍可查看，但不能新建或启用；独立 Images 接口已移除。这些厂商的模型仍可通过三种标准协议接入。

迁移来源、能力边界和验证结果见[协议迁移记录](docs/protocol-migration.md)。

路由页可以建立多个路由分组，在不同分组中配置同名模型及不同的上游渠道；每个 API 密钥在设置中绑定一个分组。旧路由和旧密钥自动归入不可删除的 `default` 分组。删除自建分组会删除其中路由，须先把已绑定的密钥改绑到其他分组。

各路由分组的自动分组配置独立保存，包括渠道匹配方式、站点投影默认模式、自动创建缺失模型和模型名归一化。旧配置归于 `default`；其他分组默认关闭，需要各自配置。渠道同步会按每个分组的规则更新。

[English](README.md)

## v2.3.0 远端压缩

在 OpenAI Responses 渠道的编辑页或站点渠道高级设置中选择远端压缩模式。支持 Codex 在 `/v1/responses` 中发送的 `compaction_trigger`（HTTP 和 WebSocket），同时保留独立的 `/v1/responses/compact` 接口。压缩请求通过 HTTP 发送给上游。普通对话沿用原有的传输设置。

| 模式 | 行为 |
| --- | --- |
| 自动（默认） | 优先原生压缩。上游明确拒绝压缩、只返回普通回答或返回已完成的空输出时，使用同一渠道、源密钥和模型生成摘要。 |
| 强制原生 | 只请求原生压缩，保留渠道和源密钥的故障转移机制。 |
| 强制兼容 | 跳过原生探测，直接调用上游 `/responses` 生成摘要。 |

自动模式按渠道、实际模型和接口分别缓存检测结果 24 小时。进程重启后重新探测。切换上游地址、源密钥、请求头或参数覆盖也会重新判断。鉴权失败、限流、超时和临时故障沿用原有错误处理。原生请求被忽略时，自动回退可能产生额外的上游费用。

在「模型测试」中分别运行「远端压缩 · 直测」和「远端压缩 · 兼容」。直测绕过缓存，请求原生 V2，并刷新已保存渠道的能力记录。兼容测试强制使用摘要。两者都只带压缩结果进行下一轮对话，核对模型能否复述随机校验码。每个模型每种测试最多发起两次请求，共用超时。测试结果会保留在同一面板中供对比。

### 长时间压缩与请求日志

V2 会缓存上游事件，校验完整结果后再写回客户端，以便在需要时安全回退到摘要。因此下游首字时间（`ftut`）可能接近总耗时。展开请求日志即可查看每次上游调用的响应头、首次输出和完成时间，以及下游首次写入时间和写入状态。所有时间都从同一次请求开始计算。若上游只在最终响应中给出内容，首次输出和完成时间会相同。写入成功仅表示服务端未检测到写入错误。

- 在「设置 → 网络与服务」中分别设置 SSE 首次心跳延迟与空闲心跳间隔。例如，首次延迟 5 秒、间隔 15 秒。两项都大于 0 时，等待 V2 压缩结果期间才能发送心跳。间隔为 0 会关闭全部 SSE 心跳。已有配置保持不变。
- SSE 心跳只适用于 HTTP 流式请求，单独计数，不计入首字或用量。首次心跳会提交 HTTP 200，之后的错误通过 SSE 事件返回。此时可从日志确认实际压缩路径。
- 在「设置 → 可靠性」中可单独设置 V2 流式压缩每次上游调用的首个有效输出超时。`0` 继承对外分组的首字超时。该设置也适用于 WebSocket 入站的 V2 压缩。

**部署提醒**　首次兼容压缩会在持久化目录生成 `data/compact.key`。请单独备份该文件，多实例共享同一份密钥。数据库导出不包含它。兼容摘要绑定访问密钥和对外分组名，后续请求要经过使用相同密钥文件的 Octopus。丢失文件或切换访问密钥、对外分组名将无法恢复原摘要。原生压缩项仍由原上游解释。文本摘要可能损失细节，依赖普通请求能够容纳待压缩的历史。

## 环境要求

需要 Go 1.25+、Node.js 22、pnpm 11.1.2。

```powershell
npm.cmd install -g pnpm@11.1.2
git clone https://github.com/Bduoluoluo/octopus.git
cd octopus
```

## 本地开发

需要使用两个终端。

终端一启动前端：

```powershell
cd web
pnpm.cmd install --frozen-lockfile
$env:NEXT_PUBLIC_API_BASE_URL = "http://127.0.0.1:8080"
pnpm.cmd dev
```

终端二在项目根目录启动后端：

```powershell
$env:OCTOPUS_SERVER_HOST = "127.0.0.1"
$env:OCTOPUS_DEBUG = "true"
go run main.go start
```

访问 <http://localhost:3000>。8080 是后端 API 端口，也提供内嵌的前端页面，但不是实时更新的开发页面。

Linux/macOS 将 `pnpm.cmd` 改为 `pnpm`，前端使用 `NEXT_PUBLIC_API_BASE_URL=http://127.0.0.1:8080 pnpm dev`，后端使用 `OCTOPUS_SERVER_HOST=127.0.0.1 OCTOPUS_DEBUG=true go run main.go start`。

调试模式允许 localhost 的 3000 端口来源。其他端口或 HTTPS 来源需在设置中配置跨域白名单。生产环境不要启用调试模式。

## 构建运行

先停止开发服务，在新终端中从项目根目录执行；每一步成功后再执行下一步。

Windows PowerShell：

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

Linux/macOS：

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

仅替换 `static/out`，不要删除整个 `static` 目录。修改前端后需要重新构建前后端。

访问 <http://localhost:8080>。编译后的程序可独立运行，不再需要 Node.js 或单独启动前端。

## Docker

推送 `v1.0.1` 这样的版本标签后，GitHub Actions 会将对应版本镜像发布到 GHCR：

```text
ghcr.io/bduoluoluo/octopus:latest
ghcr.io/bduoluoluo/octopus:latest-alpine
```

推荐的发布流程如下：

```bash
git add .
git commit -m "Release v1.0.1"
git push origin dev
git tag v1.0.1
git push origin v1.0.1
```

推送版本标签会发布 `v1.0.1` 和 `v1.0.1-alpine`，正式版本标签还会更新 `latest` 和 `latest-alpine`。`v1.0.1-rc.1` 这类预发布标签不会更新 `latest`。普通分支 push 不会发布 GHCR 镜像。也可以在仓库的 `Actions > Publish GHCR > Run workflow` 中输入已有版本标签手动执行。第一次发布的软件包可能默认为私有；如需免登录拉取，请在 GitHub Packages 中将软件包改为 `Public`。该工作流使用 GitHub 内置的 `GITHUB_TOKEN` 和 `packages: write` 权限，不需要额外配置 Token。

拉取并运行 Debian 镜像：

```bash
docker pull ghcr.io/bduoluoluo/octopus:latest
docker run -d --name octopus -v ./data:/app/data -p 8080:8080 ghcr.io/bduoluoluo/octopus:latest
```

Alpine 版本使用 `latest-alpine`。正式版本也会发布 `v1.0.0` 和 `v1.0.0-alpine` 标签，每次构建还会发布 `sha-<commit>` 和 `sha-<commit>-alpine` 标签。

先构建前端和 Linux 二进制文件，再构建镜像。以下命令请在 Linux、WSL 或 Git Bash 中执行：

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

构建 ARM64 时，将目录、Go 构建参数和 `TARGETPLATFORM` 中的 `amd64` 全部改为 `arm64`。需要 Alpine 镜像时，将 `Dockerfile.debian` 改为 `Dockerfile.alpine`。使用持久化卷运行本地镜像：

```bash
docker run -d --name octopus -v /path/to/data:/app/data -p 8080:8080 octopus:local
```

Dockerfile 要求二进制文件位于 `build/docker/linux/<架构>/octopus`。多平台 Buildx 镜像需要先准备 amd64 和 arm64 两个二进制文件。

## 登录与配置

- 初始账号密码：`admin` / `admin`，首次登录后立即修改密码。
- 配置文件：`data/config.json`，首次启动自动生成。
- 默认数据库：SQLite，路径为 `data/data.db`。保留并备份 `data/`，从相同工作目录启动以继续使用原数据。
- 常用环境变量：`OCTOPUS_SERVER_HOST`、`OCTOPUS_SERVER_PORT`（默认 `8080`）、`OCTOPUS_DATABASE_TYPE`、`OCTOPUS_DATABASE_PATH`。
- 设置中的“数据管理”可以配置日志保留时间和数据库大小上限。超过上限时，程序会删除最旧的一半中继日志。
- 渠道编辑支持单个和批量模型测试，会发送真实上游请求，可能产生费用。
- 实际转发优先使用会话绑定的源密钥，然后按 ID 从小到大尝试其余可用密钥，最后才切换渠道。启用“同通道重试”后，每轮只重试上一轮可重试的密钥，最大轮数包含首轮。已向客户端输出内容时停止切换。模型测试仍只使用所选密钥。
- 渠道编辑的“高级设置 > Prompt 后缀”可配置追加文本，留空关闭。每次发送上游请求时追加到最后一条用户消息；保留填写的空格和换行，多模态消息在末尾新增文本块。模型测试与健康检查同样生效；没有用户消息、仅有工具结果或 Embedding 请求时跳过。重试不会重复追加，也不会把后缀带入其他渠道。
- 转发响应的模型名统一改为客户端请求的名称。若上游返回模型名与实际发给上游的名称不同，日志会显示“模型不一致”，悬停可查看两者；正常路由别名不触发该标记。此标记从升级后的新请求开始记录。
- 渠道编辑中的“自定义缓存百分比”默认关闭。开启后可设置 0–100% 的左右区间，每次请求随机取一个固定比例；上下限相同即固定比例。缓存读入数量向下取整，按客户端协议返回，并同步影响本地用量与费用统计，不改变上游实际缓存或收费。已有缓存写入数量保留，缓存读入最多占用其余输入；上游未提供输入用量时不会凭空生成用量。
- OpenAI Chat/Responses 渠道的模型测试和分组测活使用流式 `/v1/responses` 请求，发送 `hi` 和内置 Codex instructions，模型名取当前被测模型，默认单次超时 10 秒。上游需要支持 Responses 接口；其他协议渠道使用原协议。
- 分组“检查”在故障转移模式下找到首个可用候选即停止；“完整探活”会继续测试其余候选。其他分组模式两者均逐项测试，均遵守渠道的“跳过健康检查”设置。

## 自动计费和资源占用

- 侧边栏可直接打开“渠道”。模型价格自动更新，旧版手工价格不再参与计费。移除“同步与定时任务”设置卡片后，后台同步仍按已有配置运行。
- 程序启动时读取内置价表与通过校验的 `data/model-prices.cache`。启动后及每 10 分钟检查一次 [Sub2API 使用的价表](https://github.com/Wei-Shaw/model-price-repo)，校验值变化才下载新表。下载或校验失败会继续使用可用价格。
- 流量详情显示计费模型、服务档位和长上下文标记。优先使用上游返回的用量，缺少输入用量时才估算。未匹配到价格的调用仍可转发，日志会提示未匹配，费用记为 0。费用供本地统计，上游实际扣费以其账单为准。
- `priority` 和 `fast` 使用模型的优先价或适用倍率，缺省为 2 倍，GPT-5.5 为 2.5 倍。`ultrafast` 的倍率取决于模型及请求时间。例如 GPT-6.2 Sol 和 Astra 在 2027 年 3 月 1 日 08:00 UTC 前按 3 倍，此后按 6 倍。`flex` 使用相应价格或半价。以最终发给上游的档位为准，上游明确降档时按较低档计。上下文长度包含缓存读写，跨过模型阈值时按整次请求计算。
- “流量”默认手动刷新，可选择实时更新。筛选或切换到后台时暂停推送。新日志默认仅保存摘要，可在“设置 → 数据管理”切换为仅失败时或全部保存正文。错误摘要仍可能包含上游片段。历史日志按原保留策略清理。
- “内存限制”默认允许 HTTP Responses 续接缓存约 32 MiB，最多保留 30 分钟，路由有更短期限时使用较短值。按最近使用情况淘汰，设为 0 会关闭本地续接缓存。超时、淘汰或关闭后，若原会话的上游连接也不可用，续接可能返回 409。此时需要重新发起会话。
- 并发请求体预算默认为 128 MiB，限制正在转发的原始请求体总量。单个 HTTP 请求超限返回 413，临时占满返回 503 并提示重试。设为 0 可关闭限制。进程总内存还包括协议转换、连接和数据库缓存。

## 许可证

详见 [LICENSE](LICENSE)。基于 [xuanli27/octopus](https://github.com/xuanli27/octopus)，API 适配代码源于 [looplj/axonhub](https://github.com/looplj/axonhub)，计费规则参考 [Sub2API](https://github.com/Wei-Shaw/sub2api/blob/v0.2.31/backend/internal/service/billing_service.go)，部分旧模型的备用价格来自 [models.dev](https://github.com/sst/models.dev)。
