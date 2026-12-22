# qlink 短链平台项目总览与当前状态（2026-12-20）

> 本文合并并取代此前 6 份分散文档，是唯一有效的项目文档；历史内容已合并去重，不再保留多份副本。
> 覆盖范围：`qlink-server`（Go 后端）、`qlink-web`（Vue 前端）、广州 Lighthouse 生产部署、中间件隔离、安全加固、统计链路、运维与回滚。
> 历史细节已合并进本文相关章节；本文只保留当前有效状态与可执行操作。

---

## 1. 系统与版本基线

| 组件 | 当前版本 / 状态 |
|---|---|
| 后端 | Go **1.27.5**（`go.mod` + `Dockerfile` 已对齐，`/health` 返回 `goVersion=go1.27.5`） |
| 基础镜像 | Alpine **3.25.1**（原 3.22.6；7 个服务镜像已重建，`/etc/alpine-release` 实测一致） |
| 前端 | Vue 3.5 / TypeScript 6 / Vite 8.4 / Node **26.14.0**（npm 11.21.3；`.nvmrc`、`engines` 与生产构建均使用 26.14.0） |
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
| `/opt/qlink/docker-compose.hardening2.yml` | 7 应用服务 compose；已改为按服务引用 `qlink/app-<svc>:hardening2`（含 env_file、`mem_limit`、healthcheck） |
| `/opt/qlink/per-service-images/<svc>/` | 方案 B 构建上下文：每个服务一个 strip 二进制 + 专用 Dockerfile，生成 `qlink/app-<svc>:hardening2` |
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
  - 镜像从 670MB 单镜像优化为 strip 后的 280MB 单镜像（方案 A），再拆为 7 个 50～58MB 独立服务镜像（方案 B）。
  - 基础镜像 Alpine 3.22.6 → 3.25.1；旧版本镜像 tag 为 `qlink/app-<svc>:alpine322`。
  - 安全基础扫描加固：RustFS 端点校验（禁环回/元数据 IP、禁重定向、禁代理）消除 SSRF 命中；CORS 仅对严格白名单 Origin 输出响应头并对非法预检返回 403；npm 开发依赖 `overrides` 修复 7 项漏洞（audit 0）。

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
- 镜像已从 670MB 单镜像优化为 **7 个按服务拆分的镜像**：`qlink/app-{gateway,account,link,data,shop,ai,streamer}:hardening2` 各 50～58MB，ENTRYPOINT 为单个二进制；共享 Alpine 基础+依赖约 12MB，7 个二进制层合计 255MB。方案 A 的单镜像 `qlink/app:hardening2`（280MB）保留作回滚。
- overview 有数据区间返回完整汇总；空区间（如 20260101-20260102）返回全 0/空数组。
- 越权更新系统域名 id=4 返回 `domain not found`。
- RabbitMQ 失败消息按 2s/10s/60s 退避，无热循环；DLQ 当前无残留。
- 主 Redis `noeviction` / 128MB，缓存 Redis `allkeys-lru` / 64MB；MySQL `max_connections=200`。
- ClickHouse 空闲 CPU ~3%，镜像清理后磁盘 38G/69G（可用 29G）。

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

## 6. 上云容量与落地建议（合并自上云评估）

```
Internet → HTTPS/CDN → gateway:8888 → account/link/data/shop/ai
                                      ↓
              MySQL(3分库+account+shop) / Redis / RabbitMQ / Kafka / ClickHouse / RustFS
                                      ↑
                                  streamer（Kafka→ClickHouse ETL）
```
- 仅 80/443 对外；8888 经反代；3306/6379/5672/9092/8123/9000 全部内网。
- 静态前端托管 Nginx/CDN，不进应用容器。

| 角色 | 规格 | 说明 |
|---|---|---|
| 应用+中间件同机起步 | 8C16G / 100G SSD / 10Mbps | 压测峰值应用内存约 68MiB，16G 主要给 MySQL/CH/Kafka |
| 应用服务 | 192M（streamer 512M） | Compose `mem_limit` / K8s limits |
| MySQL | 4C8G（或托管 2C4G 起步） | 5 个 schema，定期备份 |
| ClickHouse | 4C8G + 独立盘 | 按日分区，180 天 TTL |
| 对象存储 | 100G 起步 | RustFS/S3 |

| 方案 | 月成本粗估 | 适用 |
|---|---:|---|
| 单机自建 8C16G | 1000～1800 元 | 验证期/小流量，单点 |
| 应用单机 + 托管 MySQL/Redis | 2000～3200 元 | 推荐过渡，降低数据层运维 |
| K8s + 全托管中间件 | 5000 元起 | 多副本/弹性，复杂度高 |

上云前风险：生产凭据必须替换开发值；中间件端口不得公网暴露；上传已切 RustFS（不可退回 local）；OTel Collector 未部署（当前 `OTEL_SDK_DISABLED=true`）；ClickHouse 排序键存量表需重建回灌；Kafka 单节点 KRaft 副本因子 1；进程内 registry 仅适合单副本；构建机固定 Node 26.14.0 并补 `go test -race`。

落地步骤：准备 VPC/证书/凭据 → Compose 容器化验收（复用 E2E）→ 导入 DDL 与 CH 新表、配置备份 → 静态前端上 CDN、后端 7 服务上 Compose/systemd、接监控 → 10% 灰度观察 302/MQ/CH/错误码 → 放量并保留回滚入口。

验收：7 服务 `/health` 200；E2E 39 passed / 7 skipped / 0 failed；302 成功率 ≥99.9%；MQ 无持续积压；中间件端口公网不可达；无 OTel 导出错误；告警与备份/回滚演练通过。

---

## 7. 关键约束与历史故障经验（合并自问题清单与部署记录）

### 7.1 不可回退约束

- **接口兼容**：前端经 Nginx 前缀 `/account-server`、`/link-server`、`/data-server`、`/shop-server`、`/ai-server` 访问；token 仅放 header；响应统一 `{code,data,msg}`；18 位雪花 ID 由 `FlexInt64` 兼容字符串/数字。
- **分片固定**：`short_link` 按短码首字符选库、末字符选表；分片列表硬编码，无法在线扩分片；短码格式已固化。
- **数据安全**：MySQL 变更只走 `sql/` 增量脚本；不 DROP 现有 `aqicloud_*` 数据；共享 Redis 禁止 FLUSH/删除非 `qlink:` 前缀 key。
- **已修复能力不可回退**：RustFS 头像链路（`RUSTFS_*`、`/qlink-objects` 公网代理、bucket policy 仅 `user/*` 匿名读、魔数/空文件校验、上传限流、孤儿清理、默认头像）已上线并验证。
- **部署约束**：单台 4C/3.7GiB + Swap，共享 aurora 中间件；禁止重启 `aurora-mysql` / `aurora-redis`，否则打断 aurora 与 aipan-llm。

### 7.2 服务器复用评估结论

- 方案对比：全量新建独立栈（❌ 内存撑不住）、**复用中间件 + 独立 qlink compose/网络/账号/前缀（✅ 已采用）**、全部复用包括应用（❌ 编排强耦合，禁止）。
- 内存预算：现有三套容器约 1.1GiB；qlink 7 服务预留约 512MiB；完整新建栈需 +640MiB～1GiB，会触发 Swap，不可行。
- 风险应对：专用 MySQL 账号最小权限、RabbitMQ 独立 vhost、Kafka 独立 consumer group、Redis 前缀、CH 独立容器、所有应用容器设 memory limit。

### 7.3 历史故障与处置经验

| 事件 | 根因 | 处置 / 当前状态 |
|---|---|---|
| 服务器重启后四套项目连锁重启 | MySQL 8.4 移除 `character-set-connection` 变量 | aurora compose mysql command 显式加 `--character-set-server=utf8mb4 --collation-server=utf8mb4_bin`；已恢复 |
| 域名经反代 502，直连正常 | qlink-frontend nginx 缓存旧 gateway IP，容器重启后 IP 漂移 | proxy_pass 使用固定 `172.21.0.1:8888`；配置只读挂载，需重建容器而非 reload |
| 域名下拉"暂无数据" | 种子域名 `account_no=NULL` 不满足可见条件 | 改为 `account_no=0`；新增 `link.aqi125.cn`；当前默认 `aqi125.cn` |
| 列表短链为相对路径、二维码 `http:///code` | `domain` 存了 domainType 而非真实域名 | 后端存 `https://host`，前端按配置域名拼绝对 URL，二维码编码完整 URL |
| 统计弹窗全 0 | Kafka 埋点 `accountNo` 为字符串，streamer 断言 `float64` 失败写入 0；`DashboardRequest` 缺 Code | 埋点改 number、streamer 兼容解析、Dashboard 按 code 过滤；已修复 |
| 12-11 记录中"线上部署未完成" | 当时远程命令通道异常 | 后续已完成部署与验证，本文当前状态为准 |

---

## 8. 20 项全链路修复清单（合并自修复进度表，已去重）

| # | 级别 | 项目 | 状态 |
|---:|---|---|---|
| 1 | P0 | RPC 接口鉴权 | 完成 |
| 2 | P0 | 密码预览泄露目标 URL | 完成 |
| 3 | P0 | 批量删除未删 `short_link` | 完成 |
| 4 | P0 | 状态切换/编辑契约统一 | 完成 |
| 5 | P0 | 过期校验与回收 | 完成 |
| 6 | P0 | AB 测试缓存命中路径生效 | 完成 |
| 7 | P0 | MQ 不可用时写接口报错 | 完成 |
| 8 | P1 | 索引缺失 + Summary 缓存 | 完成 |
| 9 | P1 | Redis key 命名空间 | 完成 |
| 10 | P1 | 登录/验密限流 | 完成 |
| 11 | P1 | URL 安全检测 SSRF | 完成 |
| 12 | P1 | 缓存击穿/goroutine 膨胀 | 完成 |
| 13 | P1 | CORS/token/口令强度 | 完成 |
| 14 | P1 | 可观测性缺口 | 完成 |
| 15 | P1 | HA/双表对账/Batch.Status 缓存 | 部分完成（单机约束，见第 9 节） |
| 16 | P2 | streamer 地理查询缓存 | 完成 |
| 17 | P2 | ClickHouse FINAL/TTL | 完成 |
| 18 | P2 | 前端组件/请求/状态/首屏 | 完成 |
| 19 | P2 | 支付回调验签/死代码/短码校验 | 完成 |
| 20 | P2 | 多 IP 性能基线重做 | 完成 |

本轮追加的 IDOR、MQ DLX、流量幂等、ClickHouse 日志治理、overview、Redis 拆分、前端修复与 Go 1.27.5 升级见第 4 节。

---

## 9. 未来架构与 HA 设计（设计稿，未实施；合并自中间件编排方案）

| 组件 | 生产目标 | RTO/RPO |
|---|---|---|
| MySQL | 1 主 1 从半同步或托管 HA | <5min / <1s |
| Redis | 3 哨兵或 3 主 3 从 | <30s / <1s |
| RabbitMQ | 3 节点 quorum queue | <1min / 消息不丢 |
| Kafka | 3 broker，RF=3，min.insync.replicas=2 | <1min / 0 |
| ClickHouse | 2 副本 1 分片 | <5min / 取决于复制延迟 |
| RustFS | 4 节点纠删码或托管 S3 | <5min |
| OTel Collector / Gateway | DaemonSet+2 副本 / 3 副本+HPA | <30s / 无状态 |

配置分层：L1 镜像内置、L2 环境无关默认、L3 环境差异 overlay、L4 密钥（ExternalSecret，不进 Git）、L5 运行时临时值。密钥 90 天轮换、双凭据并存 24h、审计 180 天。

监控告警：MySQL 主从延迟>30s/连接>80%/磁盘>80%；Redis 命中率<90%/内存>80%/延迟>10ms；RabbitMQ 积压>10000 且 5min 不降；Kafka lag>10000 或 URP>0；CH P95>2s/parts 翻倍；Gateway 5xx>1%/P99>1s；全局 10min 重启≥3 次或 PVC>85%。日志统一 JSON，必含 `ts/level/service/trace_id/msg`，敏感字段采集侧脱敏。

发布流程：Git/变更单 → overlay/values → PR 评审 → CI（gofmt/vet/test、typecheck/e2e、镜像与密钥扫描）→ ArgoCD test → 审批 → 灰度 → 全量 → 验收记录。升级按存储→消息→缓存→网关→应用顺序，一次只升一个中间件；回滚保留最近 2 个可回滚版本。

路线图：P0 镜像与清单统一 → P1 编排与密钥 → P2 观测补齐 → P3 HA 与备份 → P4 升级回滚规范。验收：三环境同镜像 digest、无明文密钥、一键部署+E2E、HA 演练、三支柱可用、升级/回滚<30min。

> 当前仍为单机单实例，上述 HA/GitOps 为后续目标，不代表已上线。

---

## 10. 运维手册

### 10.1 常用命令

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

### 10.2 回滚资产

- 镜像：`qlink/app:pre-strip-20261220`（670MB 旧镜像）、`qlink/app:hardening2`（280MB 方案 A 单镜像）保留作回滚；当前使用 `qlink/app-<svc>:hardening2` 7 个独立镜像。
- Alpine 回滚：`qlink/app-<svc>:alpine322`（7 个旧基础镜像 tag）。
- 编排：旧 compose 变体与备份已清理，当前仅保留 `/opt/qlink/docker-compose.hardening2.yml`；方案 B 回滚依赖镜像 tag 与本文记录。
- 配置：`/opt/qlink/.env.rustfsmig.bak*`、`/opt/qlink/nginx/default.conf.bak-headers-20261217`、`/opt/qlink/clickhouse/memory.xml.bak-logfix-20261217`。
- 前端：旧 `web-dist.bak-*` 已清理；当前入口由 `no-cache` 保证及时切换。
- **不删除** MySQL 数据、RabbitMQ vhost、Redis `qlink:` key 或 ClickHouse 数据卷。
- 已清理明确属于 qlink 的旧功能 tag 与悬空层；`jlesage/firefox:latest`、`redis/redis-stack-server:latest` 等共享镜像未动。

### 10.3 变更纪律

- 代码与配置改动先备份、再滚动重启单服务，逐项验证 health。
- 数据库 DDL 只追加、不 DROP；迁移先 `-check` 预览，再 `-baseline`/执行。
- 共享中间件禁止重启 `aurora-mysql` / `aurora-redis` 等影响其他项目的容器；如需操作必须协调窗口。
- 临时账号、测试数据、压测脚本与 `/tmp` 产物在验证后清理。

---

## 11. 文档合并记录

以下 6 份历史文档已合并进本文并删除归档副本，避免重复维护：

| 原文档 | 合并去向 |
|---|---|
| `qlink-cloud-readiness-2026-12-11.md` | 第 6 节（上云容量与落地建议） |
| `qlink-fullchain-analysis-issues-2026-12-15.md` | 第 7.1 节（关键约束） |
| `qlink-fullchain-analysis-fix-status-2026-12-15.md` | 第 8 节（20 项修复清单）与第 5.3 节（性能基线） |
| `qlink-guangzhou-lighthouse-reuse-assessment-2026-12-11.md` | 第 7.2 节（服务器复用评估） |
| `qlink-lighthouse-deployment-2026-12-11.md` | 第 2 节（部署配置）与第 7.3 节（历史故障经验） |
| `qlink-middleware-orchestration-design-2026-12-11.md` | 第 9 节（未来架构与 HA 设计） |

> 本文为唯一有效项目文档；历史状态以本文"当前状态"为准。
