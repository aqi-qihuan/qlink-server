# qlink 短链平台项目总览与当前状态（2026-12-20）

> 本文合并并取代此前 6 份分散文档（归档于 `docs/archive-2026-12-20/`）。
> 覆盖范围：`qlink-server`（Go 后端）、`qlink-web`（Vue 前端）、广州 Lighthouse 生产部署、中间件隔离、安全加固、统计链路、运维与回滚。
> 历史细节如需追溯，请查看归档文档；本文只保留当前有效状态与可执行操作。

---

## 1. 系统与版本基线

| 组件 | 当前版本 / 状态 |
|---|---|
| 后端 | Go **1.27.5**（`go.mod` + `Dockerfile` 已对齐，`/health` 返回 `goVersion=go1.27.5`） |
| 前端 | Vue 3.5 / TypeScript 6 / Vite 8.4 / Node **>=26.14.0**（构建机 Node 22 亦可构建当前锁文件） |
| 线上入口 | <https://link.aqi125.cn>、<https://aqi125.cn>（同机 Nginx 反代） |
| 备案号 | 豫ICP备2021007034号-1（已在三语语言包与页脚更新） |
| 代码仓库 | `https://github.com/aqi-qihuan/qlink-server`、`https://github.com/aqi-qihuan/qlink-web`（均 `master`） |
| 部署形态 | 单台广州 Lighthouse `lhins-8w1w37al`，Docker Compose 独立 compose 项目 `qlink`，独立网络 `qlink-net` |

### 后端服务

| 服务 | 端口 | 职责 |
|---|---:|---|
| `gateway` | 8888 | 统一反向代理、IP 限流、服务注册表 |
| `account` | 8001 | 账号、JWT、流量包、RPC 流量扣减/确认 |
| `data` | 8002 | ClickHouse 访问统计、CSV 导出、合并 overview |
| `link` | 8003 | 短链 CRUD、缓存旁路 302 跳转、AB 路由 |
| `shop` | 8005 | 商品、订单、支付回调 |
| `ai` | 8006 | AI 能力（需真实 LLM 端点才启用） |
| `streamer` | 8007（metrics/health） | Kafka→DWD→DWM→DWS→ClickHouse 四段 ETL |

### 数据面

- MySQL 8.4：`aqicloud_account`、`aqicloud_link_0/1/a`、`aqicloud_shop`；专用账号 `qlink`；`max_connections=200`（`SET PERSIST` 持久化）。
- Redis：主实例 `aurora-redis`（128MB / `noeviction`）保存配额、锁、验证码、限流、跳转缓存；独立 `qlink-cache-redis`（64MB / `allkeys-lru`）保存 streamer 的 visitor / UV / geo 高频键。
- RabbitMQ：vhost `qlink`，独立账号；业务交换机与 short_link / traffic / order 队列；每个消费队列新增 `.retry` 与 `.dlq`。
- Kafka：ODS→DWD→DWM→DWM-UV 四个 topic；streamer 独立 consumer group。
- ClickHouse：`visit_stats.visit_stats`，`ReplacingMergeTree(ts)`，按天分区，180 天 TTL；系统日志表写入已关闭。
- RustFS：bucket `qlink`，头像对象存储，路径 `/qlink-objects/user/*` 匿名读。

---

## 2. 当前生产部署配置

### 2.1 文件与路径

| 路径 | 用途 |
|---|---|
| `/opt/qlink/.env.rustfsmig` | 生产环境变量（JWT/RPC/DB/Redis/MQ/Kafka/CH/RustFS、`CACHE_REDIS_ADDR/PWD`、`OTEL_SDK_DISABLED=true`、`CORS_ALLOWED_ORIGINS`） |
| `/opt/qlink/docker-compose.hardening2.yml` | 7 应用服务的 compose 编排（含 env_file、`mem_limit`、healthcheck） |
| `/opt/qlink/hardening2/` | 当前 7 个服务二进制；构建 `qlink/app:hardening2` 镜像的上下文；旧版本以 `*.bak-go1274` 等保留 |
| `/opt/qlink/web` / `/opt/qlink/web-dist` | 前端源码与静态产物；`index.html` 为 `no-cache`，`/assets/` 为 `immutable` |
| `/opt/qlink/nginx/default.conf` | qlink-frontend 的 nginx 配置（安全响应头、缓存策略、SPA 回退） |
| `/opt/qlink/clickhouse/` | 独立 ClickHouse 数据、日志、`memory.xml`（系统日志表已 disable） |
| `/opt/aurora/nginx/nginx.conf` 与 `conf.d/link.aqi125.cn.conf` | 根域名与 `link.aqi125.cn` 反代、安全头、短链正则路由 |

### 2.2 隔离设计

- **编排**：独立 compose project `qlink` + 外部网络 `qlink-net`；不加入 `aurora-network`，不修改 nexus / aurora / aipan 的 compose。
- **数据库**：`qlink` 专用账号仅授权 5 个业务库；迁移只追加、不 DROP；`initschema --baseline` 记账。
- **Redis**：所有业务 key 带 `qlink:` 前缀；禁止 FLUSHDB；关键键与高频缓存分实例。
- **RabbitMQ**：独立 vhost `qlink`，与 aurora 的 `/` vhost 隔离。
- **Kafka**：streamer 独立 consumer group；topic 可共用，offset 独立。
- **ClickHouse**：独立容器（768MiB 上限），不复用 aurora 已退出的 CH。
- **网络**：不新增公网端口；443 已存在；业务端口仅本机/内部访问；中间件端口公网不可达。

### 2.3 Nginx 与域名

- `link.aqi125.cn`：`location ~ ^/[0-9a-zA-Z]+$` → gateway 8888（短链跳转）；其余路径 → qlink-frontend 8083。
- `aqi125.cn`：根路径 → qlink-frontend；短链同样由 302 路由处理。
- 安全响应头：`X-Frame-Options: SAMEORIGIN`、`X-Content-Type-Options: nosniff`、`Referrer-Policy: strict-origin-when-cross-origin`、`Strict-Transport-Security: max-age=31536000`。
- 缓存：`index.html` 每次校验；带哈希的 `/assets/*` 长期缓存，避免浏览器继续使用旧 JS 导致"修复不生效"。
- 注意：aurora-nginx 未加入 `qlink-net`，proxy_pass 使用固定的 `172.21.0.1:8083/8888`；若网桥 IP 变化需同步改 conf 并 reload。

---

## 3. 关键运行机制与契约

### 3.1 短链域名

- 官方短链域名：`aqi125.cn`（id=4）；管理域 `link.aqi125.cn`（id=3）保留但不再作为新建默认；`g1.fit`、`devsq.cn` 已停用。
- 后端 `short_link.domain` 统一存为 **`https://host`**（`normalizeShortDomain`），兼容旧缓存前端；前端 `urlListhandle` 同时支持 scheme 与裸 host。
- 默认域名由 `VITE_SHORT_DOMAIN=https://aqi125.cn` 决定，不依赖后端列表自然顺序。
- 前端以字符串传递 64 位雪花 ID；后端 `FlexInt64` 兼容 number/string，避免 JS 精度丢失或 `invalid request body`。

### 3.2 访问统计

- 后端 `POST /api/visit_stats/v1/overview`：一次请求并发返回 `dashboard / trend / region / referer / device`。
- `frequent_referer`、`device_info` 与 overview 均支持 `startTime/endTime`（YYYYMMDD）时间过滤；旧接口保留兼容。
- 前端打开统计面板/切换日期只发 **1 个 overview 请求**（小时趋势在单日范围时仍单独请求），并用请求序号防止旧响应覆盖新区间。
- 空数据时后端返回空数组、前端显示 0 与"暂无数据"；切换日期前重置汇总值，避免重复累加。

### 3.3 MQ 重试与流量扣减

- 消费者启动时声明 `<queue>.retry`（`x-dead-letter-exchange=""`，DLX 回原队列；队列 TTL 60s）与 `<queue>.dlq`。
- 处理失败按 **2s → 10s → 60s** 退避重投；第 3 次仍失败则进入 DLQ；不再 `Nack(requeue=true)` 热循环。
- Add/Del/Update 具备幂等：相同 code/账号/URL 的重复投递视为成功，不生成重复短码。
- 流量扣减以 `biz_id`（短链 code）幂等；新增 `POST /api/traffic/v1/confirm`（rpc-token 保护），短链真正落库后才把 traffic_task 置为 `FINISH`，避免 60s 延迟消息错误退款。

### 3.4 资源预算

| 对象 | 配置 |
|---|---|
| MySQL | `max_connections=200` |
| link | 3 个分库各 `MaxOpenConns=12`、`MaxIdleConns=4` |
| account / shop | 15 / 10 |
| data / streamer | 15 / 15 |
| 主 Redis | 128MB / `noeviction` |
| 缓存 Redis | 64MB / `allkeys-lru`（仅 streamer 高频键） |
| ClickHouse | 768MiB 上限；系统日志表写入关闭；`max_server_memory_usage_to_ram_ratio=0.7` |

---

## 4. 安全与正确性加固记录

### 4.1 已修复（按阶段）

- **P0 功能/安全（12-15）**：RPC 鉴权、密码预览不泄露目标 URL、批量删除同步删除 `short_link`、状态/编辑契约统一、过期校验与回收、AB 缓存命中路径生效、MQ 不可用写接口报错。
- **P1 加固（12-15/16）**：索引与 Summary 缓存、Redis key 命名空间、登录/验密限流、SSRF 防护、singleflight 与有界队列、CORS 白名单/bcrypt/token header、可观测性噪声清理、双表对账与 Batch.Status 缓存失效。
- **P2 优化（12-15/16）**：streamer 地理缓存、ClickHouse FINAL/TTL、前端组件拆分与统计缓存、支付回调强制验签、多 IP 压测基线。
- **本轮追加（12-17/20）**：
  - 域名与 AB 测试 IDOR：所有按 ID 操作强制 `account_no` 归属校验；域名创建/更新强制 CUSTOM 并校验 host。
  - MQ DLX 退避 + DLQ、流量扣减幂等与 confirm、连接池预算、MySQL `max_connections=200`。
  - ClickHouse 系统日志表关闭，空闲 CPU 从 ~145% 降至 ~3%，磁盘释放约 9G。
  - 统计 overview 合并查询与时间过滤；Redis 拆分；前端默认域名、二维码、批量选择、请求竞态、定时器泄漏。
  - nginx 安全响应头；备案号更新。
  - Go 1.27.3 → 1.27.5（安全补丁）。

### 4.2 仍需注意

- 单机单实例：中间件与应用均为单副本，无法在本机做 MySQL/Redis/RabbitMQ/Kafka 主从或多副本；需新增节点或迁云托管。
- `qlink` MySQL 账号当前仍有 DDL 权限；生产建议拆分为只读账号与迁移账号。
- OTel Collector 未部署，线上设置 `OTEL_SDK_DISABLED=true` 避免导出噪声；如需链路追踪需补 Collector。
- ClickHouse 排序键历史表与当前 DDL 差异、Kafka 单节点 KRaft 副本因子 1，均为既有约束。
- 前端 UI 自动化点验（默认域名弹窗、桌面二维码、批量选择）尚未完全覆盖，代码/类型检查/构建/API 已验证；建议后续补 Playwright 用例。

---

## 5. 验证与基线

### 5.1 当前门禁

```bash
# 后端
cd ~/Projects/link/qlink-server
go version                 # go1.27.5
go test ./...              # 全部通过
make ci                    # 本地 pre-push 门禁（可选）

# 前端
cd ~/Projects/link/qlink-web
npm run typecheck
npm run build
```

### 5.2 线上验收

```bash
for p in 8001 8002 8003 8005 8006 8888; do curl -fsS http://127.0.0.1:$p/health; done
curl -fsS https://link.aqi125.cn/
curl -sI https://link.aqi125.cn/ | grep -iE 'x-frame|x-content|referrer|strict-transport'
```

当前实测：

- 7 个服务 health 200；`/health` 显示 `goVersion=go1.27.5`；`web=200`。
- overview 有数据区间返回完整汇总；空区间（如 20260101-20260102）返回全 0/空数组。
- 越权更新系统域名 id=4 返回 `domain not found`。
- RabbitMQ 失败消息按 2s/10s/60s 退避，无热循环；DLQ 当前无残留。
- 主 Redis `noeviction` / 128MB，缓存 Redis `allkeys-lru` / 64MB；MySQL `max_connections=200`。
- ClickHouse 空闲 CPU ~3%，磁盘 39G/69G（可用 27G）。

### 5.3 性能基线（2026-12-16，多 IP 压测）

| 接口 | 总 QPS | 成功 QPS | 成功 P50/P95 (ms) |
|---|---:|---:|---:|
| 跳转（经 gateway） | 1375.8 | 1375.8 | 13.58 / 24.08 |
| 跳转（直连 link） | 2418.2 | 2418.2 | 7.72 / 13.57 |
| 列表 | 841.6 | 841.6 | 22.78 / 37.32 |
| 统计 dashboard | 1190.2 | 1190.2 | 15.74 / 27.87 |
| 建链（MQ 异步） | 436.0 | 272.0 | 22.17 / 31.18 |

> 单机 4C4G、100 个 XFF 源 IP 轮换；HTTP 200 不等于业务成功，建链 656 个业务错误已单列。网关转发使跳转 QPS 从直连 2418 降到约 1376。

---

## 6. 运维手册

### 6.1 常用命令

```bash
# 服务状态与重启
docker compose -p qlink -f /opt/qlink/docker-compose.hardening2.yml ps
docker compose -p qlink -f /opt/qlink/docker-compose.hardening2.yml restart qlink-link

# 日志
docker logs --since 30m qlink-link
docker logs --since 30m qlink-streamer

# RabbitMQ 队列（vhost qlink）
curl -s -u "$MQ_USER:$MQ_PWD" 'http://127.0.0.1:15672/api/queues/qlink' | jq -r '.[] | [.name,.messages] | @tsv'

# Redis
docker exec aurora-redis redis-cli -a "$REDIS_PWD" info memory
docker exec qlink-cache-redis redis-cli -a "$CACHE_REDIS_PWD" dbsize

# ClickHouse
docker exec qlink-clickhouse clickhouse-client --user default --password "$CH_PWD" \
  --query "select count() from visit_stats.visit_stats"
```

### 6.2 回滚资产

- 二进制：`/opt/qlink/hardening2/*.bak-go1274`、`*.bak-mqfix-20261217` 等。
- 配置：`/opt/qlink/.env.rustfsmig.bak*`、`/opt/qlink/nginx/default.conf.bak-headers-20261217`、`/opt/qlink/docker-compose.hardening2.yml.bak-redisfix-20261217`、`/opt/qlink/clickhouse/memory.xml.bak-logfix-20261217`。
- 前端：保留最近的 `web-dist.bak-20261216-mobile`；当前入口由 `no-cache` 保证及时切换。
- **不删除** MySQL 数据、RabbitMQ vhost、Redis `qlink:` key 或 ClickHouse 数据卷。

### 6.3 变更纪律

- 代码与配置改动先备份、再滚动重启单服务，逐项验证 health。
- 数据库 DDL 只追加、不 DROP；迁移先 `-check` 预览，再 `-baseline`/执行。
- 共享中间件禁止重启 `aurora-mysql` / `aurora-redis` 等影响其他项目的容器；如需操作必须协调窗口。
- 临时账号、测试数据、压测脚本与 `/tmp` 产物在验证后清理。

---

## 7. 文档归档索引

| 归档文件 | 摘要 |
|---|---|
| `qlink-cloud-readiness-2026-12-11.md` | 前后端联调结论与上云资源/风险/成本评估 |
| `qlink-fullchain-analysis-issues-2026-12-15.md` | 全链路问题清单（P0/P1/P2 定义与证据） |
| `qlink-fullchain-analysis-fix-status-2026-12-15.md` | 20 项问题修复状态与多 IP 压测明细 |
| `qlink-guangzhou-lighthouse-reuse-assessment-2026-12-11.md` | 广州服务器复用评估（只读盘点、方案 B） |
| `qlink-lighthouse-deployment-2026-12-11.md` | 首次部署记录、隔离设计、历史故障与恢复 |
| `qlink-middleware-orchestration-design-2026-12-11.md` | 中间件容器化/HA/GitOps 设计稿（未实施） |

> 归档文档仅作历史追溯；与本文冲突时以本文为准。
