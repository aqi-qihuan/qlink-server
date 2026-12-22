# qlink-server

短链 link 系统的 Go 实现（7 个长运行服务 + `initschema` 一次性 CLI）。

## 当前状态（2026-12-21）

- **Go 1.27.5**（`go.mod` 与 `Dockerfile` 已对齐）；`go test ./...` 全通过。
- **Alpine 3.25.1**（原 3.22.6；7 个服务容器 `/etc/alpine-release` 实测一致）。
- 生产运行在广州 Lighthouse `lhins-8w1w37al`：Docker Compose 独立项目 `qlink` + 独立网络 `qlink-net`，复用 aurora 的 MySQL/Redis/RabbitMQ/Kafka/RustFS，独立 ClickHouse。
- 线上入口：<https://link.aqi125.cn>、<https://aqi125.cn>；备案号 豫ICP备2021007034号-1。
- 7 个服务：`gateway(8888) / account(8001) / data(8002) / link(8003) / shop(8005) / ai(8006) / streamer(8007)`；全部 `/health` 200。
- 镜像按服务拆分（方案 B）：`qlink/app-<svc>:hardening2` 各 50～58MB，单镜像仅含一个 strip 二进制 + Alpine 基础层；已从早期 670MB 共享镜像压缩而来。
- 生产总览、架构、安全加固、运维与回滚：**[docs/CURRENT_STATE.md](docs/CURRENT_STATE.md)**。
- 前后端升级标准化 SOP（步骤/回滚/验证/可复用检查清单）：**[docs/UPGRADE_PLAYBOOK.md](docs/UPGRADE_PLAYBOOK.md)**。
- 前后端深度缺陷审计与修复方案：**[docs/DEFECT_AUDIT.md](docs/DEFECT_AUDIT.md)**。
- 下方 `go-stack.sh` / systemd / Java 切换章节为**本地开发与回滚入口**，不代表当前生产形态。

## 生产部署速查

```bash
# 服务状态 / 单服务重启
docker compose -p qlink -f /opt/qlink/docker-compose.hardening2.yml ps
docker compose -p qlink -f /opt/qlink/docker-compose.hardening2.yml restart qlink-link

# 健康与版本
for p in 8001 8002 8003 8005 8006 8888; do curl -fsS http://127.0.0.1:$p/health; done
curl -sI https://link.aqi125.cn/ | grep -iE 'x-frame|x-content|referrer|strict-transport'

# 按服务重建镜像（构建上下文 /opt/qlink/per-service-images/<svc>/）
for svc in gateway account link data shop ai streamer; do
  docker build -t "qlink/app-$svc:hardening2" "/opt/qlink/per-service-images/$svc"
done
docker compose -p qlink -f /opt/qlink/docker-compose.hardening2.yml \
  up -d --force-recreate qlink-gateway qlink-account qlink-link qlink-data qlink-shop qlink-ai qlink-streamer
```

生产关键约束：基础镜像 Alpine 3.25.1；MySQL `max_connections=200`；主 Redis `noeviction/128MB` 与缓存 Redis `allkeys-lru/64MB` 分离；RabbitMQ 每队列有 `.retry` + `.dlq`；ClickHouse 系统日志表已关闭；短链域名统一 `https://aqi125.cn`。

回滚资产：当前仅保留 7 个 `qlink/app-<svc>:hardening2`；历史回滚 tag、单镜像、旧 compose 变体与源码/二进制备份已清理，回滚按 git commit 与 `/opt/qlink/per-service-images` 重建。

## 目录结构

```text
cmd/                     7 个服务入口 + initschema 一次性 CLI
internal/                按服务分包的业务实现
internal/common/telemetry OTel + Prometheus 公共包
deployments/dev/resources/go-stack.sh  宿主 systemd 起停脚本
deployments/dev/systemd/  定时 CI service/timer 模板
sql/                     MySQL DDL；sql/clickhouse/ 为 ClickHouse DDL（MySQL init 不执行）
tools/                   本地 CI、全链路联调、PV 回归脚本
tests/integration/       Go 集成测试
scripts/githooks/        pre-commit / pre-push / commit-msg
docs/CURRENT_STATE.md    生产总览、架构、安全加固、运维与回滚（唯一有效项目文档）
```

## 环境准备

```bash
cd ~/Projects/link/qlink-server
cp .env.example .env
# 按需填写 JWT_SECRET、DB/Redis/MQ/CH/RustFS 凭据；本机已有对齐 link-stack 的 .env（gitignored）
bash deployments/dev/resources/go-stack.sh build
```

关键变量：

| 变量 | 说明 |
|---|---|
| `JWT_SECRET` | account/link/data/shop 启动强校验，必须非默认；用环境变量，不入库 |
| `MYSQL_HOST/PORT` | 现有 `shortlink-mysql`，宿主 `127.0.0.1:3307` |
| `REDIS_HOST/PORT/PWD` | 现有 `shortlink-redis`；生产为主 Redis（配额/锁/验证码/跳转缓存） |
| `CACHE_REDIS_ADDR/PWD` | 生产独立缓存 Redis（streamer visitor/UV/geo），未配置时回退主 Redis |
| `RABBITMQ_URL` | 现有 `shortlink-rabbitmq`，vhost `dev`；生产 vhost `qlink` |
| `KAFKA_BROKERS` | 现有 `shortlink-kafka`，宿主 `127.0.0.1:9092` |
| `CLICKHOUSE_ADDR/DB` | `127.0.0.1:8123` / `visit_stats`（Go 版新库） |
| `RUSTFS_ENDPOINT/BUCKET` | `127.0.0.1:9010` / `aqicloud-link` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `http://127.0.0.1:12800/v1/traces` |
| `STREAMER_METRICS_PORT` | 默认 `8007` |

> `PORT` 不写入 `.env`：7 个服务共用同一个键，`go-stack.sh` 按单元注入 `Environment=PORT=<port>` 覆盖。

## 运行与验收

```bash
bash deployments/dev/resources/go-stack.sh start
bash deployments/dev/resources/go-stack.sh status

for p in 8888 8001 8002 8003 8005 8007; do
  curl -fsS "http://127.0.0.1:${p}/health" >/dev/null
  curl -fsS "http://127.0.0.1:${p}/metrics" >/dev/null
done

go test -race ./... -count=1 -timeout=10m
python3 tools/full_integration_test.py
python3 tools/pv_chain_regression.py --no-start
```

预期：

- 5 个业务 HTTP 服务 + gateway + streamer 均 `/health` 200；streamer 的 health/metrics 在 `8007`。
- `/metrics` 包含 `qlink_http_requests_total`、`go_goroutines`、`process_resident_memory_bytes`。
- 全量联调 `PASS=44 / FAIL=0 / SKIP=2`（AI 两项因未启 LLM 跳过）。
- PV 回归 6 条断言全通过，Kafka 4 段 ETL 写入 `visit_stats.visit_stats`。

## 内存档位（2026-11-09 优化）

`go-stack.sh` 按 4000 请求 / 32 并发压测峰值收紧：

| 单元类型 | `MemoryHigh` | `MemoryMax` | `GOMEMLIMIT` |
|---|---:|---:|---:|
| gateway / account / link / data / shop / ai | 96M | 192M | 128MiB |
| streamer | 256M | 512M | 320MiB |

- 压测峰值：普通服务 cgroup 6.6–15.6 MiB，streamer 16.3 MiB，合计 67.9 MiB；新硬顶仍有 10–20 倍余量。
- `GOMEMLIMIT` 是 Go runtime 软限，让 GC 在接近 cgroup 硬顶前主动归还内存，避免直接触发 `MemoryMax`。
- 宿主硬顶合计从 **3328 MiB（3.25 GiB）** 降到 **1472 MiB（1.44 GiB）**。
- 共享容器限额由 Java 仓库的 `deployments/dev/resources/mem-profile.sh` 切换：
  ```bash
  # Go 优化档：容器 cap 8320 MiB
  bash ~/Projects/aqicloud-short-link/deployments/dev/resources/mem-profile.sh go --apply

  # Java 回滚档：容器 cap 10368 MiB（切回 Java 前执行）
  bash ~/Projects/aqicloud-short-link/deployments/dev/resources/mem-profile.sh java --apply
  ```

## 数据面

- MySQL 继承 Java 版库表；Go 版增量表由 `sql/30~34` 补齐。
- ClickHouse 不复用 Java 的 `default.visit_stats`（`DateTime` / `MergeTree`），Go 使用 `visit_stats.visit_stats`（`UInt64` 毫秒 / `ReplacingMergeTree`）。DDL 在 `sql/clickhouse/visit_stats.sql`，需手工执行：
  ```bash
  curl -sS -u "$CLICKHOUSE_USER:$CLICKHOUSE_PWD" \
    'http://127.0.0.1:8123/' --data-binary 'CREATE DATABASE IF NOT EXISTS visit_stats'
  curl -sS -u "$CLICKHOUSE_USER:$CLICKHOUSE_PWD" \
    'http://127.0.0.1:8123/' --data-binary @sql/clickhouse/visit_stats.sql
  ```
- Redis key 统一使用 `qlink:` 前缀（如跳转缓存 `qlink:sl:redirect:*`）；从 Java 切换时应清理旧的无前缀/旧前缀 key，生产禁止 FLUSH 非 qlink key。
- Kafka 必须独占消费：Go `streamer` 与 Java 4 个 Flink 作业不能同时运行。

## 可观测性

- OAP 已开启 `SW_TRACEQL_ENABLE_DATASOURCE_OTLP=true`；Go 启动 span 与 HTTP span 写入 `sw_otlp_span-YYYYMMDD` 索引。
- `status_code` 为 OTLP 语义：`0=UNSET`、`1=OK`、`2=ERROR`；当前验收错误 span 为 0。
- `OTEL_SDK_DISABLED=true` 可关闭 trace，仅保留 `/metrics`。

## 本地 CI

```bash
bash tools/ci-local.sh pre-commit   # gofmt / vet / 敏感信息
bash tools/ci-local.sh pre-push    # + go mod verify / race 测试 / build
bash tools/ci-local.sh nightly     # + compose config / 可选 lint/vuln
make ci                            # 等价于 pre-push
make ci-nightly                    # 等价于 nightly
make install-hooks                 # 安装 Git Hooks
make install-ci-timer              # 安装每日 03:00 systemd --user timer
```

GitHub Actions 不启用：本地门禁已覆盖，且避免 artifacts/Packages 配额问题。

## 与 Java 栈切换 / 回滚

端口与 Java 完全重叠，采用停机切换，不并行启动。

```bash
# Go -> Java 回滚
bash ~/Projects/link/qlink-server/deployments/dev/resources/go-stack.sh stop
bash ~/Projects/aqicloud-short-link/deployments/dev/resources/host-stack.sh start

# Java -> Go 切换
bash ~/Projects/aqicloud-short-link/deployments/dev/resources/host-stack.sh stop
bash ~/Projects/link/qlink-server/deployments/dev/resources/go-stack.sh start
```

回滚演练已验证：Java 9 单元 active、gateway 302 正常、3 次访问使 `default.visit_stats` 行数 +1；随后停 Java、恢复 Go 栈，PV 回归再次通过。

## 已知延后项

- OIDC workspace / 多工作区仍 deferred，不阻塞本次切换。
- `ai:8006` 需要真实 LLM endpoint 才启用；默认不启动。
- 生产为单机单实例：中间件 HA、服务多副本、OTel Collector、ClickHouse 排序键存量迁移仍需新增节点或云托管后实施，详见 `docs/CURRENT_STATE.md`。

### Schema 初始化与版本化

`cmd/initschema` 已改为幂等版本化工具（不再无条件 `DROP TABLE`）：

```bash
# 默认：库非空则跳过基础 DDL（不清库），只执行未记录的 migration
go run ./cmd/initschema

# 存量库首次升级：把现有 migration 标记为已执行，不重跑 ALTER TABLE
go run ./cmd/initschema -baseline

# 只预览将要执行的操作，不写任何数据（CI 可用）
go run ./cmd/initschema -check

# 显式清库重建（危险！会 DROP 所有基础表）
go run ./cmd/initschema -fresh
```

已执行的 migration 版本记录在 `aqicloud_link_0.schema_migrations`。新增 DDL 时按序号加 `sql/NN_*.sql` 并加入 `cmd/initschema/main.go` 的 `migrations` 列表即可。
