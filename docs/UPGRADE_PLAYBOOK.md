# qlink 短链平台前后端升级标准化操作手册（SOP）

| 项 | 内容 |
|---|---|
| 版本 | v1.0 |
| 日期 | 2026-12-21 |
| 适用项目 | `qlink-server`（Go 后端）+ `qlink-web`（Vue 前端） |
| 适用范围 | 安全修复、性能治理、依赖/运行时升级、镜像瘦身、前端改造、配置变更与日常发布 |
| 配套文档 | 项目总览：`docs/qlink-project-guide-2026-12-20.md` / `qlink-server/docs/CURRENT_STATE.md` |

> 本手册基于 2026-12-15 ～ 2026-12-21 期间实际操作整理，命令与路径可直接套用；涉及密钥请用环境变量或占位符，不要写入仓库。

---

## 1. 升级背景与目标

### 1.1 背景

qlink 短链平台由 Go 7 服务（gateway/account/link/data/shop/ai/streamer）与 Vue 3 + Vite 前端组成，部署在广州 Lighthouse 单机 Docker Compose 上，复用 aurora 的 MySQL/Redis/RabbitMQ/Kafka/RustFS，独立 ClickHouse。近期一次集中升级覆盖以下问题：

- **安全与正确性**：域名/AB 测试越权（IDOR）、MQ 失败无限热重投、流量扣减不幂等且会被 60s 延迟消息错误退款、缺失请求限流/鉴权/SSRF/CORS 加固。
- **性能与稳定性**：ClickHouse 系统日志表导致 ~145% CPU、Redis 单实例 allkeys-lru 会淘汰配额/锁键、MySQL 连接池总和远超 `max_connections`、统计面板多次全表 `FINAL` 查询。
- **依赖与运行时**：Go 1.27.3 落后于安全补丁、Alpine 3.22.6 落后于 3.25.1、Node 构建基线不统一。
- **交付效率**：应用镜像 670MB（继承旧镜像层 + 未 strip 二进制 + 单镜像装 7 个服务）；`/opt` 下遗留大量旧版本/存档/备份。

### 1.2 升级目标

| 目标 | 验收口径 |
|---|---|
| 消除已知安全缺陷 | IDOR/越权请求被拒且资源不变；RPC/限流/SSRF/CORS 策略生效 |
| MQ 失败可恢复 | 失败消息按退避重试，超限进入 DLQ，无热循环；重复投递幂等 |
| 流量账务正确 | 短链落库后 traffic_task 置 `FINISH`，60s 延迟消息不再退款；重试不重复扣减 |
| 统计性能可扩展 | referer/device 支持时间过滤；统计面板一次 overview 请求；Redis 策略隔离 |
| 中间件稳定 | ClickHouse 空闲 CPU 降至低位；MySQL 连接预算小于上限；磁盘可回收 |
| 基础镜像升级 | Go 1.27.5、Alpine 3.25.1、Node 26.14.0 / npm 11.21.3 |
| 镜像瘦身 | 按服务拆分镜像，单镜像 ≤60MB；容器内仅一个二进制 |
| 可回滚、可追溯 | 保留回滚 tag、验证记录、文档唯一有效版本 |

### 1.3 升级原则

1. **先只读盘点，再改配置**：确认当前使用中的版本/挂载/引用，避免误删。
2. **先备份，再变更**：二进制、镜像 tag、配置、动过的数据都要可回退。
3. **小步实施、逐项验证**：安全 → 后端 → 中间件 → 统计 → 前端 → 镜像/运行时 → 清理。
4. **不动共享资源**：不重启/删除共享 MySQL/Redis/RabbitMQ/Kafka/其他项目备份与受保护镜像。
5. **以代码和验证为准**：不凭经验判断；所有结论用 `go test`、`vue-tsc`、`/health`、接口实测、镜像层检查确认。
6. **清理前先列清单**：只删明确属于本项目的旧 tag/悬空层/存档，保留最新版与回滚资产。

---

## 2. 涉及的前后端模块与变更范围

### 2.1 后端（qlink-server）

| 模块 | 最近变更 | 关键文件/配置 |
|---|---|---|
| 通用/安全 | Go 1.27.5；MySQL 连接池收紧；MQ retry + DLQ + 退避 | `go.mod`、`internal/common/mq/rabbitmq.go`、`internal/common/config/mysql.go`、各服务 `cmd/*/main.go` |
| link | 域名/AB IDOR 修复；建链幂等；流量 confirm RPC；域名校验；短链字符串雪花 ID 兼容 | `internal/link/controller/domain.go`、`abtesting_controller.go`、`short_link.go`、`internal/link/service/*`、`internal/link/request/flex_int.go` |
| account | 流量扣减按 `biz_id` 幂等；`/api/traffic/v1/confirm`；连接池 | `internal/account/service/traffic_service.go`、`controller/traffic.go`、`cmd/account/main.go` |
| data | referer/device 时间过滤；`/api/visit_stats/v1/overview` 并发合并查询 | `internal/data/service/visit_stats_service.go`、`controller/visit_stats.go`、`cmd/data/main.go` |
| streamer | visitor/UV/geo 高频键迁移到独立缓存 Redis；Go 1.27.5 重建 | `internal/streamer/pipeline.go`、`cmd/streamer/main.go` |
| 其他服务 | shop/ai/gateway 统一重建镜像、连接池规范化、Alpine 3.25.1 运行时 | `cmd/{shop,ai,gateway}/main.go`、镜像上下文 |

### 2.2 前端（qlink-web）

| 模块 | 最近变更 | 关键文件 |
|---|---|---|
| 短链管理 | 默认域名选 `aqi125.cn`（`VITE_SHORT_DOMAIN`）；二维码仅渲染可见 canvas；批量选择随列表重置；编辑字段契约 | `src/views/shortChain/ShortChain.vue`、`components/ShortChainFound.vue`、`ShortChainMain.vue` |
| 数据统计 | 单次 `overview` 请求合并 dashboard/trend/region/referer/device；空数据兜底；请求序号防旧响应覆盖 | `src/views/shortChain/components/echart/ShortChainEchart.vue`、`src/api/dataServer.ts` |
| 其他 | 清理定时器/窗口监听泄漏；MapEchart 不原地修改 props；Node 26.14.0 基线 | `PwdCheck.vue`、`UrlSafetyCheck.vue`、`MapEchart.vue`、`docs/index.html`、`README.md` |

### 2.3 部署与中间件

| 层 | 最近变更 |
|---|---|
| 镜像 | 670MB 共享单镜像 → strip 后 280MB 单镜像（方案 A）→ 7 个 50～58MB 按服务镜像（方案 B） |
| 运行时 | Alpine 3.22.6 → 3.25.1；Go 1.27.5；Node 26.14.0（npm 11.21.3） |
| MySQL | `max_connections=200`（持久化）；link 3 分片各 12 连接，account 15、shop 10、data/streamer 15 |
| Redis | 主实例 128MB `noeviction`；独立 `qlink-cache-redis` 64MB `allkeys-lru`（streamer visitor/UV/geo） |
| RabbitMQ | 每个消费队列新增 `.retry`（DLX 回原队列，TTL 60s）与 `.dlq`；失败按 2s/10s/60s 退避，3 次后入 DLQ |
| ClickHouse | 关闭 trace/metric/async_metric/part/text 系统日志写入；保留 `visit_stats` 180 天 TTL |
| Nginx | 根域/`link.aqi125.cn` 增加安全响应头；`index.html` no-cache、`/assets/*` immutable |
| 文件系统 | 清理 `/opt/qlink` 旧目录/旧 compose/源码存档、`/opt/_backup-2026121*-*` qlink 备份；保留在用目录与最新构建上下文 |

---

## 3. 升级步骤与执行顺序

> 原则：**先安全与数据正确性，再性能/中间件，再前端，再镜像/运行时，最后清理与文档**。每一步都先备份，再做单点验证。

### Phase 0：盘点与备份

1. 记录当前版本、健康与挂载：
   ```bash
   cd /opt/qlink
   docker compose -p qlink -f docker-compose.hardening2.yml ps
   for p in 8001 8002 8003 8005 8006 8888; do curl -fsS http://127.0.0.1:$p/health; done
   docker inspect $(docker ps -q) --format '{{range .Mounts}}{{println .Source}}{{end}}' | sort -u
   ```
2. 备份配置/镜像/二进制到明确路径，并保留最近回滚 tag；确认受保护镜像与其他项目备份名单。
3. 建立变更清单（待改文件、待重启服务、待清理项）。

### Phase 1：后端安全与功能修复

1. 修复 IDOR：所有按 ID 操作强制带 `account_no` 条件（域名 Update/Delete/Status；AB Get/Update/Start/Stop/Delete/Statistics），无归属返回“资源不存在”。
2. 修复契约与校验：域名只允许 CUSTOM、校验 host；`FlexInt64` 兼容字符串雪花 ID。
3. 跑 `go test ./...`，逐项 curl 验证越权、密码预览、RPC token、限流等。

### Phase 2：MQ、流量与中间件

1. MQ：声明 `.retry`/`.dlq`，失败走退避+DLQ；add/update/delete 幂等（相同 code/账号/URL 视为成功）。
2. 流量：`Reduce` 按 `biz_id` 幂等；新增 confirm RPC（rpc-token）；短链落库后置 `FINISH`。
3. 连接池：先提高/确认 MySQL `max_connections`，再收紧各服务池；核对 `SHOW VARIABLES LIKE 'max_connections'` 与 `SHOW STATUS LIKE 'Max_used_connections'`。
4. Redis 拆分：新增 cache 实例（allkeys-lru），主实例改 noeviction/128MB；迁移 streamer 高频键，验证 key 分布。
5. ClickHouse：修改配置禁用系统日志表（先备份、先 `select 1` 验证），`TRUNCATE` 历史系统日志表；观察空闲 CPU 与磁盘。

### Phase 3：统计与后端构建发布

1. 给 `FrequentReferer/DeviceInfo` 增加时间过滤；新增 `overview` 并发聚合接口并保留旧接口。
2. 构建全部后端二进制（Go 1.27.5）：
   ```bash
   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOFLAGS='-trimpath -tags=netgo' \
     go build -ldflags='-s -w' -o /out/<svc> ./cmd/<svc>
   ```
3. 分批上传（单批 ≤150MB 防超时），替换构建上下文 → 重建镜像 → 滚动重启 → 校验 health 与 goVersion。

### Phase 4：前端改造与发布

1. 改统计面板为 overview 单请求 + 请求序号；修默认域名、二维码、批量选择、定时器清理、MapEchart 排序。
2. 更新 Nginx 安全头与缓存策略；`nginx -t` 后 reload/重建只读挂载容器。
3. 用 Node 26.14.0 验证并构建：
   ```bash
   docker run --rm -v /opt/qlink/web:/app -w /app node:26.14.0-alpine \
     sh -c 'node -v && npm -v && npm run typecheck && npm test && npm run build'
   cp -a /opt/qlink/web/dist/. /opt/qlink/web-dist/
   ```
4. 验证 `web=200`、静态资源 hashed chunk、`index.html` 为 no-cache。

### Phase 5：镜像瘦身与运行时升级

1. **方案 A（止血）**：不再继承旧镜像；干净 `alpine` + `-ldflags="-s -w"` + 单条 `COPY` 7 个二进制；保留旧镜像 tag 回滚。
2. **方案 B（推荐目标形态）**：每服务一个目录（单二进制 + Dockerfile），构建 `qlink/app-<svc>:hardening2`；compose 改按服务 `image`，并移除 `command:` 避免传给新 ENTRYPOINT。
3. **Alpine 升级**：拉取新版本 → 对当前镜像打回滚 tag（如 `:alpine322`）→ 更新 7 个 Dockerfile 与仓库 Dockerfile → 重建 → 滚动重启 → 验证 `/etc/alpine-release`。
4. **Go/Node 基线**：更新 `go.mod`/Dockerfile 与 `package.json`/`.nvmrc`/文档，使用对应版本实际构建/测试通过。

### Phase 6：验证、清理与文档

1. 执行第 6 节全部验收项。
2. 清理**明确属于本项目**的旧 tag、悬空层、旧目录/存档（详见 §5.4）。
3. 更新唯一有效项目总览与 README；提交并推送两端仓库。

---

## 4. 关键配置与依赖变更

| 项 | 变更前 | 变更后 | 说明 |
|---|---|---|---|
| Go | 1.27.3 | **1.27.5** | `go.mod` / Dockerfile；安全补丁 |
| Alpine | 3.22.6 | **3.25.1** | 7 服务镜像实测 `/etc/alpine-release` |
| Node / npm | 未统一（构建机 Node 22） | **Node 26.14.0 / npm 11.21.3** | `package.json engines`、`.nvmrc`、文档、构建镜像统一 |
| 镜像 | 670MB 单镜像共用 | 7 个 `qlink/app-<svc>:hardening2`（50～58MB） | 单镜像仅含一个 strip 二进制；回滚 tag `:alpine322`、`qlink/app:hardening2`、`qlink/app:pre-strip-20261220` |
| MySQL | `max_connections=50`；池上限过高 | **`max_connections=200`**；link 12×3、account 15、shop 10、data/streamer 15 | `SET PERSIST` 持久化；`MaxIdleConns` 对应收紧 |
| Redis | 单实例 32MB/allkeys-lru | 主：**128MB/noeviction**；cache：**64MB/allkeys-lru** | 主库存配额/锁/验证码/跳转缓存；cache 存 streamer visitor/UV/geo |
| RabbitMQ | 失败 `Nack(requeue=true)` 热循环 | `.retry`（TTL 60s，DLX 回原队列）+ `.dlq`；2s/10s/60s，最多 3 次 | 保留原队列名与 exchange，新增队列由 `Consume` 自动声明 |
| 流量任务 | 所有 task 最终 `CANCEL`（被延迟退款） | 落库后 `confirm` → `FINISH`；按 `biz_id` 幂等 | `/api/traffic/v1/confirm` 需 rpc-token |
| ClickHouse | 系统日志表高频写入（~145% CPU） | 关闭 `trace_log/metric_log/asynchronous_metric_log/part_log/text_log`；清理历史表 | 修改 `memory.xml` 后 `select 1` 验证；TTL 保留 180 天 |
| Nginx | 无安全头；旧静态缓存 | 加 `X-Frame-Options`/`X-Content-Type-Options`/`Referrer-Policy`/`HSTS`；`index.html` no-cache、assets immutable | 变更前备份、`nginx -t`、reload/重建 |
| 环境变量新增 | — | `CACHE_REDIS_ADDR` / `CACHE_REDIS_PWD` | 未配置时 streamer 回退主 Redis；写入 `.env.rustfsmig` |

---

## 5. 数据兼容与回滚方案

### 5.1 数据兼容性

- MySQL 只做增量/局部 UPDATE（归属校验、状态置位），不 DROP 表；`max_connections` 用 `SET PERSIST` 持久化。
- Redis key 前缀统一 `qlink:`；拆分只影响写入实例，旧 key 自然过期或按前缀清理；**不执行 FLUSHDB/FLUSHALL**。
- RabbitMQ 不修改既有队列参数（仅新增 `.retry/.dlq`）；当前无积压时可安全切换，DLQ 无残留。
- ClickHouse 只关闭系统日志表写入并清理系统日志表；`visit_stats` 数据与 180 天 TTL 不动。
- 前端静态资源 hash 化，`index.html` no-cache，发布后无需手动清浏览器缓存。

### 5.2 回滚矩阵

| 层 | 回滚方式 | 当前可用的回滚资产 |
|---|---|---|
| 前端 | 恢复上一版 `web-dist` 或备份 dist | `/opt/qlink/web-dist` 当前版本；旧 `web-dist.bak-*` 已清理，可按 git commit 重新构建 |
| 服务镜像 | compose 中将对应服务 `image` 切回旧 tag | Alpine 旧版 `qlink/app-<svc>:alpine322`；单镜像 `qlink/app:hardening2`（280MB）；`qlink/app:pre-strip-20261220`（670MB） |
| 后端代码 | checkout 上一提交重构建 | git 历史（`qlink-server`/`qlink-web`） |
| 配置 | 恢复 `.bak` 文件并 reload/重启 | `.env.rustfsmig.bak*`、`nginx/default.conf.bak-headers-20261217`、`clickhouse/memory.xml.bak-logfix-20261217` |
| MySQL | 从备份恢复或逆向 SQL | 变更前逻辑备份；不要执行 `--fresh` |
| Redis | 策略/实例配置恢复 | 主 Redis 配置；cache 实例可按需保留/删除容器（不删数据卷） |
| ClickHouse | 恢复 `memory.xml` 备份并重启 | `memory.xml.bak-logfix-20261217`；数据目录不动 |

### 5.3 回滚操作示例

```bash
# 1) 单服务切回上一步镜像（示例：link）
docker compose -p qlink -f /opt/qlink/docker-compose.hardening2.yml stop qlink-link
# 编辑 compose：qlink-link 的 image 改为 qlink/app-link:alpine322（Alpine 回滚）
# 或全部 7 个服务改为 qlink/app:hardening2（方案 A 单镜像回滚；保留 SVC 环境变量）
docker compose -p qlink -f /opt/qlink/docker-compose.hardening2.yml up -d --force-recreate qlink-link
curl -fsS http://127.0.0.1:8003/health

# 2) 配置回滚（示例：ClickHouse）
cp /opt/qlink/clickhouse/memory.xml.bak-logfix-20261217 /opt/qlink/clickhouse/memory.xml
docker restart qlink-clickhouse && sleep 8
docker exec qlink-clickhouse clickhouse-client --user default --password "$CH_PWD" --query 'select 1'
```

### 5.4 清理纪律（重要）

- **只处理明确属于本项目的旧 tag/悬空层/存档**；删除前逐项列出并确认无容器挂载、无 systemd/cron/脚本引用。
- **受保护共享镜像禁止操作**：`jlesage/firefox:latest`、`redis/redis-stack-server:latest`。
- **其他项目备份禁止操作**：`/opt/aurora`、`/opt/nexus`、`/opt/aipan-llm`、`/opt/1panel`、`/opt/_backup-upgrade-20261214-*`（aurora 升级备份）。
- 保留当前在用目录：`/opt/qlink/clickhouse`、`web`、`web-dist`、`nginx`、`per-service-images`、`pw-cache`、唯一 compose。
- 保留最近回滚镜像与最新版镜像；不要用 `docker image prune` 一刀切，优先按明确 tag/ID 删除。

---

## 6. 验证与测试要点

### 6.1 门禁命令

```bash
# 后端
cd ~/Projects/link/qlink-server
go version                       # go1.27.5
gofmt -l . && go test ./...

# 前端
cd ~/Projects/link/qlink-web
npm run typecheck
npm test                         # 最近基线：3 files / 27 tests passed
npm run build

# 运行态
for p in 8001 8002 8003 8005 8006 8888; do curl -fsS http://127.0.0.1:$p/health; done
curl -sI https://link.aqi125.cn/ | grep -iE 'x-frame|x-content|referrer|strict-transport'
```

### 6.2 验收清单

| 检查项 | 通过标准 |
|---|---|
| 服务健康 | 7 容器 healthy；5 个业务端口 + gateway 均 200；`web=200` |
| Go 版本 | `/health` 返回 `goVersion=go1.27.5` |
| Alpine 版本 | 7 容器 `/etc/alpine-release` 均为 `3.25.1` |
| 短链跳转 | 已知短链返回 302 且目标正确 |
| 越权修复 | 系统域名 id=4 更新返回 `domain not found`；AB 所有按 ID 操作带归属校验 |
| 统计过滤 | overview 有数据区间返回完整汇总；空区间全 0/空数组 |
| MQ 重试 | 失败消息只出现 2s/10s/60s 退避日志，无热循环；DLQ 无残留 |
| 流量确认 | 新链路 traffic_task 为 `FINISH`，60s 后不回退；相同 bizId 不重复扣减 |
| MySQL | `max_connections=200`；`Max_used_connections` 明显低于上限 |
| Redis | 主库 `noeviction/128MB`；cache 库 `allkeys-lru/64MB`；访客键只在 cache 库 |
| ClickHouse | 系统日志表行数停止增长；空闲 CPU 低位；磁盘可用空间充足 |
| 镜像 | 7 个镜像各 50～58MB；ENTRYPOINT 为单个二进制；无重复层 |
| Nginx | 两个域名均返回 4 个安全响应头；`index.html` no-cache |
| 受保护资源 | `jlesage/firefox:latest`、`redis/redis-stack-server:latest` 仍在；其他项目未受影响 |

### 6.3 最近一次升级的实际验证结果

- `go test ./...` 全通过；前端 `vue-tsc` 通过、27 单测通过、`vite build` 成功（Node 26.14.0 / npm 11.21.3）。
- 7 容器 `/health` 及业务接口均为 200，`web=200`，`025oiz90` 跳转 302 正常。
- overview 区间查询 `20261210-20261217` 返回 `dashboard=2, trend=1, region=1, referer=1, device=1`；空区间返回全 0/空数组。
- ClickHouse 空闲 CPU 由 ~145% 降至 ~3%；系统日志表停止增长；磁盘从 48G/69G 降至约 37G/69G。
- 镜像从 670MB 降至 7×50～58MB；Go 1.27.5、Alpine 3.25.1、Node 26.14.0 已上线。

---

## 7. 常见问题与注意事项

| 现象 | 根因 | 处理/预防 |
|---|---|---|
| 镜像 670MB，远超 Go 服务预期 | `FROM qlink/app:local` 继承旧 270MB 二进制层；本地未加 `-s -w`；7 个服务共用一个镜像 | 用干净基础镜像；Go 构建加 `-ldflags="-s -w"`；按服务拆镜像；构建上下文不放 `.bak` |
| 镜像层重复、容器里看不到旧文件但体积不降 | Docker 低层仍保留旧文件，上层覆盖隐藏但按层累加 | 用 `docker history` 查层；重建而非在旧镜像上 `COPY` |
| 新镜像启动失败/healthcheck 失败 | 换基础镜像后缺 `wget`/时区/用户；compose 残留 `command` 传给新 ENTRYPOINT | 运行时基础镜像保留 `ca-certificates tzdata wget` + `app` 用户；移除旧 `command` |
| ClickHouse 改配置后重启失败（Tag mismatch） | XML 标签未正确闭合或语法不支持 | 改前备份；用 `config.d` 合法结构；重启后 `select 1` 验证；失败立即回滚 |
| RabbitMQ 日志暴涨、CPU 高 | handler 失败 `Nack(requeue=true)` 立即重投；Timestamp 为空时无限循环 | 使用 `.retry` TTL 退避 + `.dlq` + 最大重试；保证消息 Timestamp；handler 幂等 |
| 流量包越用不扣/延迟退款 | traffic_task 永远是 LOCK，60s 延迟消息执行回滚 | 短链落库后调用 confirm 置 `FINISH`；按 `biz_id` 幂等；延迟消息只回滚未确认任务 |
| Redis 配额/锁偶发失效 | `allkeys-lru` 淘汰关键键 | 主 Redis `noeviction`；高频访客键放独立 LRU 实例；关键 key 带 TTL |
| MySQL `Too many connections` | 各服务连接池总和 > `max_connections`；gorm 未设池 | 先核对/提高 `max_connections`，再按服务预算收紧 `SetMaxOpenConns/IdleConns` |
| 前端改动上线后“没生效” | 浏览器命中旧 `index.html`/旧 JS chunk | `index.html` no-cache、assets immutable；发布后确认 index 引用新 hash |
| 列表/创建接口 `invalid request body` | JS 无法安全表示 64 位雪花 ID，发送字符串而 Go `int64` 拒绝 | 后端用 `FlexInt64` 兼容字符串/数字；不要在前端做 `Number()` 转换 |
| 前端脚本在旧 Node 报错 | `package.json engines` 要求 >=26.14.0，实际机器用 Node 22 | 统一 Node 26.14.0 + npm 11.21.3；保留 `.nvmrc` 与 README；构建用对应 node 镜像 |
| `npm ci`/依赖安装异常 | 锁文件与平台可选依赖、网络代理问题 | 先 `npm ci --dry-run`；在固定版本容器内安装；避免混用 Node 22/26 |
| Nginx 改了配置不生效 | 配置只读挂载，`nginx -s reload` 对容器外文件可能不生效；或缓存旧上游 IP | 修改后 `nginx -t`；必要时重建容器；上游用固定地址或服务发现 |
| 清理磁盘误删共享资源 | 直接 `docker image prune -a` / 删除 `/opt/_backup*` 会伤及其他项目/镜像 | 先盘点引用与挂载；只按明确 tag/ID 删除 qlink 项；保护镜像单独记录并复核 |
| 推送 GitHub 失败（GnuTLS handshake） | 本地代理不稳定 | 使用 `HTTPS_PROXY` 环境变量重试；确认代理端口可用；失败不强行绕过校验 |
| 安全基础扫描命中 SSRF / CORS | 配置驱动的 HTTP 客户端请求、CORS 响应头被静态规则标记 | 对存储端点做 scheme/host/端口校验、DialContext 禁环回/元数据 IP、禁重定向与代理；CORS 严格校验白名单 Origin，仅命中白名单才输出 ACA* 头，非法预检 403；对测试代码中断言头的命中按误报复核 |

---

## 8. 可直接套用的模板与检查清单

### 8.1 升级方案文档模板

```markdown
# <项目/服务> 升级方案（<日期>）

## 1. 背景与目标
- 当前版本 / 目标版本
- 要解决的问题（安全/性能/依赖/交付）
- 验收指标（可量化）

## 2. 影响范围
| 模块 | 变更 | 文件/配置 | 影响服务 |

## 3. 实施步骤与顺序
1. 备份与回滚资产确认
2. 代码/配置变更
3. 中间件/数据层变更
4. 构建与发布
5. 验证

## 4. 数据兼容与回滚
- 是否改 schema/data/key/queue？兼容策略？
- 回滚触发条件、回滚步骤、责任人

## 5. 风险与应对
| 风险 | 概率 | 影响 | 缓解措施 |
```

### 8.2 升级前检查清单

- [ ] 记录当前版本/健康/关键指标/磁盘可用空间
- [ ] 列出容器挂载、systemd/cron/脚本引用，确认无在途依赖
- [ ] 备份二进制/镜像 tag/配置/数据库（如涉及）
- [ ] 记录受保护镜像与其他项目备份白名单
- [ ] 确认目标版本（Go/Alpine/Node/依赖）与实际环境一致
- [ ] 列出本次升级的验收项和回滚触发条件
- [ ] 清理/变更操作全部按“先列清单再执行”

### 8.3 实施检查清单

- [ ] 后端 `gofmt` + `go test ./...` 通过
- [ ] 安全修复覆盖正常/越权/异常路径
- [ ] MQ 重试退避与幂等已覆盖；流量 confirm 生效
- [ ] 连接池预算 ≤ `max_connections`；Redis 策略正确
- [ ] ClickHouse 配置备份后可启动，系统日志表停止增长
- [ ] 前端 `npm run typecheck`、`npm test`、`npm run build` 通过
- [ ] Nginx `nginx -t` 通过；安全头/缓存策略生效
- [ ] 镜像为单服务单二进制、无重复层；旧 tag 保留可回滚
- [ ] 基础镜像版本在容器内实测一致（`/etc/alpine-release`、`/health goVersion`、Node version）

### 8.4 发布后验证清单

- [ ] `docker compose ps` 全部 healthy
- [ ] 全部 `/health` 200；`/health` 版本字段正确
- [ ] 核心业务回归：跳转 302/目标正确、创建/删除、统计 overview、登录
- [ ] 关键接口空/有数据区间结果正确；越权拒绝
- [ ] 日志无新增 panic/error/热循环；MQ 无积压/DLQ 无残留
- [ ] 资源：CPU/内存/磁盘/连接数在预期范围
- [ ] 受保护镜像、其他项目服务与备份未受影响
- [ ] 文档/README 已同步，提交已推送

### 8.5 回滚检查清单

- [ ] 确认问题层（前端/镜像/配置/中间件/数据）
- [ ] 选择回滚单元（单服务 tag / 全部单镜像 / 配置备份 / DB 备份）
- [ ] 执行回滚并重启单服务或必要组件
- [ ] 健康检查 + 核心业务回归通过
- [ ] 记录回滚原因、时间线、后续修复项
- [ ] 确认没有删除其他项目资源/受保护镜像

### 8.6 镜像构建与发布模板

```dockerfile
# per-service Dockerfile：构建上下文仅放一个 strip 二进制
FROM alpine:3.25.1
RUN apk --no-cache add ca-certificates tzdata wget \
 && cp /usr/share/zoneinfo/Asia/Shanghai /etc/localtime \
 && echo Asia/Shanghai > /etc/timezone \
 && apk del tzdata \
 && addgroup -S app && adduser -S app -G app
USER app
COPY --chown=app:app {{SERVICE}} /usr/local/bin/{{SERVICE}}
EXPOSE {{PORT}}
ENTRYPOINT ["/usr/local/bin/{{SERVICE}}"]
```

```bash
# Go 静态 strip 构建
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOFLAGS='-trimpath -tags=netgo' \
  go build -ldflags='-s -w' -o /out/{{SERVICE}} ./cmd/{{SERVICE}}

# 构建并保留旧版回滚 tag
docker tag qlink/app-{{SERVICE}}:{{CURRENT_TAG}} qlink/app-{{SERVICE}}:rollback-{{DATE}}
docker build -t qlink/app-{{SERVICE}}:{{NEW_TAG}} /opt/qlink/per-service-images/{{SERVICE}}
```

```yaml
# compose 按服务镜像（每个服务独立 image；无旧 command 参数）
services:
  qlink-{{SERVICE}}:
    image: qlink/app-{{SERVICE}}:{{TAG}}
    container_name: qlink-{{SERVICE}}
    env_file: [.env.rustfsmig]
    networks: [qlink-net]
    environment:
      SVC: {{SERVICE}}
    healthcheck:
      test: ["CMD-SHELL", "wget -qO- http://127.0.0.1:{{PORT}}/health >/dev/null 2>&1 || exit 1"]
```

### 8.7 变更记录模板

```markdown
## <日期> <项目> 升级记录
- 版本：Go <old>→<new> / Alpine <old>→<new> / Node <old>→<new>
- 代码提交：后端 <sha>，前端 <sha>
- 部署：镜像 tag <old>→<new>；回滚 tag <...>
- 配置变更：<env/compose/nginx/CH/MySQL/Redis>
- 验证：<命令与结果摘要>
- 清理：<删除项/保留项/受保护项>
- 备注：<遗留风险/后续事项>
```

---

## 9. 一页版执行摘要（可贴在变更单上）

1. **备份与清单**：版本、挂载、配置、数据、受保护资源。
2. **安全修复**：归属校验、RPC/限流/SSRF/CORS、输入校验。
3. **数据链路**：MQ 退避/DLQ/幂等、流量确认、连接池、Redis 策略。
4. **中间件**：ClickHouse 日志治理、磁盘清理、MySQL/Redis 参数核对。
5. **前端**：接口合并与竞态、默认域名/二维码/选择、构建与缓存。
6. **镜像/运行时**：strip + 干净基础镜像 + 按服务拆分；Go/Alpine/Node 基线升级。
7. **验收**：health/版本/业务回归/指标/受保护资源。
8. **清理与文档**：只删明确属于本项目的旧项；同步唯一文档并提交推送。
