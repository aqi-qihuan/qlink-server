# qlink 短链平台前后端深度缺陷审计报告

| 项 | 内容 |
|---|---|
| 日期 | 2026-12-22 |
| 审计基线 | `qlink-server@3cd2633`、`qlink-web@86e5f81` |
| 审计范围 | Go 后端 7 服务、Vue 3 前端、MQ/Kafka/ClickHouse 数据链路、中间件与部署契约 |
| 方法 | 四个维度并行静态审查 + 关键 P0/P1 逐行源码复核；未修改业务代码 |
| 分级 | **P0**：数据错误/资损/安全漏洞/核心功能不可用；**P1**：高概率一致性/可用性/体验缺陷；**P2**：边界、运维与健壮性 |

> 说明：以下条目均为当前代码实际存在的问题；已在前几轮修复并复核有效的项（IDOR 基础归属、MQ 退避/DLQ 基本机制、confirm、连接池、Redis 拆分、CORS 白名单核心、存储 SSRF 防护、FlexInt64 短链分页 ID 等）不重复列入，仅在末节“已核查无问题”中列出。涉及生产 `.env` 实际取值的项已标注“需生产复核”。

## 修复状态（2026-12-22 更新）

| 批次 | 状态 | 提交 |
|---|---|---|
| P0（14 项） | **14/14 已修复并上线** | `qlink-server@69ff679`、`qlink-web@906c776` |
| P1（31 项） | **31/31 已处理并上线**（含 P1-18 编辑域名透传与 P2-5 清空字段契约） | `qlink-server@82857e5`、`qlink-web@23df6a8` |
| P2（25 项） | **25/25 已修复并上线**（含 update clear 字段/域名同步、仓库 compose 移除弱默认凭据、registry HTTP 鉴权、停机顺序与 metrics recovery） | 本轮 P2 提交 + 收尾提交 |

AGI 工具化改造（2027-01-01）：新增 `internal/agent` 与迁移 `sql/37_agent_ai.sql`；开放 6 个 MCP/Function Calling 工具（link_create / link_resolve / link_insights / link_disable / guest_drafts_migrate / link_search_by_intent）及 JSON-RPC `/api/agent/v1/mcp`；新增 `short_link_semantic` 语义元数据与规则意图检索；新增 `agent_event_subscription`/`agent_event_delivery_log` 与 ClickHouse 事件 Webhook（HMAC-SHA256 + SSRF 防护 + 重试）/SSE Stream；游客 L0 工具目录 `sample:true`，真实工具无 token 统一 401 fail-closed。

游客优先（guest-first）落地（2026-12-27）：后端 `internal/guest` 显式白名单 L0 示例（sample:true/mode/notice/受控枚举/分层限流/总开关 `GUEST_DEMO_ENABLED`），`LoginInterceptor` 无 token 改 HTTP 401；前端本地游客草稿（24h/20 条）、示例工作台与样例面板、非侵入登录解锁、登录 redirect 回原路径、登录后显式迁移与失败保留；Playwright 新增 `e2e/guest-first.spec.ts`。

E2E 回归追加修复（2026-12-23）：前端 `ShortChainMain` props 响应式丢失；批量删除与 MQ 并发导致 `deleted` 计数为 0；AB 启动时间 MySQL 秒级四舍五入导致立即分发不生效；AB 停止后无法删除；运行镜像删除 `tzdata` 导致 `TZ=Asia/Shanghai` 退化为 UTC；URL 安全检查超时阻塞建链。已全部修复并复测通过。

线上验证：7 服务 `/readyz` 与 `/health` 全部 200，`web=200`；Go 全量测试、`go vet`、前端 typecheck/27 单测/build 全绿；受保护镜像 `jlesage/firefox:latest`、`redis/redis-stack-server:latest` 未动。历史回滚 tag 已于 2026-12-22 清理，当前仅保留 7 个 `qlink/app-<svc>:hardening2`（回滚按 git commit 重建）。

---

---

## 一、P0 缺陷（14 项，建议优先全部修复）

### P0-1 原始 URL 含 `&` 时跳转与展示被截断，碰撞重试还会改写落库 URL
- **表现/触发**：创建 `https://example.com/p?a=1&b=2`，302 `Location` 与列表/复制/二维码均变成 `b=2`；AB 变体 URL 同样截断；若碰撞重试时 `OriginalUrl` 含 `&`，`AddUrlPrefixVersion` 会把 URL 前半段当数字版本递增后写回脏数据。
- **原因**：Java 旧数据格式 `snowflakeId&url` 的剥离函数 `RemoveUrlPrefix` 直接切第一个 `&`，但 Go 当前存的是裸 URL；前端 `urlListhandle` 复制了同样假设。
- **模块/位置**：`qlink-server/internal/common/util/md5.go:21-33,37-56`；`internal/link/controller/link_api.go:185,277,301`；`internal/link/service/short_link_service.go:120,178,247`；`qlink-web/src/views/shortChain/ShortChain.vue:173-194`；`internal/common/util/md5_test.go:42-52`。
- **修复**：`RemoveUrlPrefix` 仅在匹配 `^\d{15,20}&https?://` 时剥离前缀；`AddUrlPrefixVersion` 同理仅处理数字前缀；碰撞重试不要改写 `addReq.OriginalUrl`，改用独立 `hashVersion` + `PrepareUrlForHash`；前端 `urlListhandle` 同步改为正则判断；补裸 URL 含 `&` 的单测。
- **验收**：创建并访问含多个查询参数的短链，`Location`、列表、二维码完全一致；人为制造碰撞后落库 URL 不变。

### P0-2 付费下单金额字段名不匹配，支付必然失败
- **表现/触发**：`/scheme` 选套餐 → `/payPage` 支付，后端恒返回 `price mismatch`，无法创建订单。
- **原因**：前端发 `payAmount`，后端 `ConfirmOrderRequest.PayAmount` 的 JSON tag 为 `realPayAmount`，绑定后为 0。
- **模块/位置**：`qlink-web/src/views/payPage/PayPage.vue:186-191`；`qlink-server/internal/shop/request/order.go:9-10`；`internal/shop/service/order_service.go:59-62`。
- **修复**：前端改发 `realPayAmount: totalAmount`（或后端兼容双字段）；金额始终以服务端商品表为准，不信任 URL query 里的 `amount`。
- **验收**：微信/支付宝各下单成功返回 `code_url`/`out_trade_no`；篡改 `?amount=0.01` 被服务端拒绝。

### P0-3 支付成功后的流量包发放消息体契约断裂
- **表现/触发**：任意支付回调成功（或 5 分钟延迟关单反查已支付）发布 `PRODUCT_ORDER_PAY`，消费者必然报 `unexpected end of JSON input`，重试 2s/10s/60s 后进 DLQ；用户付费后得不到流量包与会员等级；发布失败时 `SetNX` 已置位，支付重推被丢弃。
- **原因**：生产者只填 `EventMessage.BizId/AccountNo`，`Content` 为空；消费者 `handleOrderPay` 却从 `Content` 反序列化 `outTradeNo/buyNum/product{...}`。
- **模块/位置**：`qlink-server/internal/shop/controller/callback.go:127-186`；`internal/shop/service/order_service.go:239-248`；`internal/account/service/traffic_service.go:270-308`；`internal/common/model/event_message.go:4-9`。
- **修复**：消费者按 `BizId`（outTradeNo）查订单表+商品表自行组装流量包，不依赖 `Content`；发布失败时删除 `pay:callback:<outTradeNo>` 并让回调返回非 SUCCESS 以便重推；`traffic` 表按 `out_trade_no` 幂等。
- **验收**：模拟支付回调 → `order.traffic.queue` 成功消费、流量包与会员等级正确；重复投递不重复发包；MQ 恢复后最终一致。

### P0-4 AB 测试创建未校验短链归属，可跨账号劫持任意短链跳转
- **表现/触发**：账号 A 用账号 B 的 `code` 调 `POST /api/ab_test/v1/add` 并 start，访问 B 的短链时 302 到 A 的 `targetUrl`。
- **原因**：此前 IDOR 修复只覆盖 link 端点与 AB 按实验 ID 的 `findOwned`；`Create` 以 `shortLinkCode` 关联短链时缺失归属校验，`FindActiveByShortLinkCode`/`GetVariantForDispatch` 也不带 `account_no`。
- **模块/位置**：`qlink-server/internal/link/service/abtesting_service.go:59-83,173-200,340-407`；`internal/link/repository/abtesting_repo.go:42-49`；`cmd/link/main.go:211-221`。
- **修复**：`Create` 按 `RouteShortLink(code)` 查对应分片 `short_link` 表确认 `code=? AND account_no=? AND del=0`；`FindActiveByShortLinkCode`/`GetVariantForDispatch` 增加 `account_no` 条件；`Start` 再次校验短链仍属该账号并加 `(account_no, short_link_code, status)` 唯一索引。
- **验收**：双账号集成测试，A 用 B 的 code 创建 AB 必须失败，B 的 `Location` 不受影响。

### P0-5 目标 URL 协议未校验，密码验证后可触发存储型 XSS / 危险协议跳转
- **表现/触发**：创建 `javascript:alert(document.domain)`、`data:`、相对路径或含 CRLF 的 URL 可成功；带密码短链经 `verify-password` 返回后前端 `window.location.href = targetUrl` 在同源执行 JS；AB 变体同样写入 `Location`。
- **原因**：`URLSafeChecker` 仅是可选 `/url_safe_check` 接口，未在 Add/Update/AB/VerifyPassword/Dispatch 强制调用；前端创建表单只校验非空。
- **模块/位置**：`qlink-server/internal/link/request/short_link_add.go:4-22`；`internal/link/controller/short_link.go:74-78,160-181`；`internal/link/service/short_link_service.go:339-341,385-387`；`internal/link/controller/link_public.go:70,80`；`internal/link/controller/link_api.go:304`；`internal/link/service/abtesting_service.go:99-107`；`qlink-web/src/views/preview/LinkPreview.vue:112-118`、`ShortChainFound.vue:126-129`。
- **修复**：抽出 `util.ValidateRedirectURL`：仅允许 `http/https`、Host 非空、无 CR/LF/控制字符、长度 ≤1024；在 Add/Update/AB/VerifyPassword/Dispatch 全部强制校验；前端创建与预览跳转前同样校验；存量脏数据命中时拒绝下发 `Location`。
- **验收**：各入口提交 `javascript:`、`data:`、`/relative`、`https://ok.com\r\nSet-Cookie:x` 均被拒绝；存量脏数据不执行。

### P0-6 批量删除短链 ID 精度丢失，误删/删不掉
- **表现/触发**：勾选短链批量删除，`ids` 经 `Number()` 转换 18 位雪花 ID 失真，后端返回 `deleted 0, failed N` 或命中其他 ID。
- **原因**：`mappingId` 以字符串保留精度，但批量删除用 `Number()` 转回 JS number；`request.ts` 大整数白名单不处理数组元素；后端 `IDs []int64` 拒绝字符串。
- **模块/位置**：`qlink-web/src/views/shortChain/components/ShortChainMain.vue:243`；`ShortChain.vue:207`；`src/utils/request.ts:28-29`；`qlink-server/internal/link/request/operation.go:38-41`。
- **修复**：前端 `ids` 保持字符串数组；后端 `BatchDeleteRequest.IDs` 改为 `[]FlexInt64`（复用 `request/flex_int.go`）；或在序列化层逐项还原裸数字字符串（不经 JS Number）。
- **验收**：用 18 位雪花 ID 勾选 2 条批量删除，抓包确认完整精度，`deleted:2`，列表与跳转均失效。

### P0-7 修改分组名必然失败且前端假成功
- **表现/触发**：编辑分组名后端返回 `invalid request body`，界面却弹“修改成功”。
- **原因**：分组 ID 以 `String(item.id)` 发出，`request.ts` 白名单未包含 `id`，后端 `LinkGroupUpdateRequest.ID int64` 无法绑定；`Edit` 未 `await` 且无条件 `message.success`。
- **模块/位置**：`qlink-web/src/views/shortChain/components/ShortChainMenu.vue:69-78`；`src/utils/request.ts:28-29`；`qlink-server/internal/link/controller/link_group.go:46,129-137`、`request/link_group.go:9-11`。
- **修复**：将 `id` 加入请求白名单或后端改 `FlexInt64`；`Edit` `await` 写结果并按 `res.code` 分支提示，成功后再刷新。
- **验收**：改名后刷新仍为新名；构造失败响应不出现成功提示。

### P0-8 DWD `is_new` 解析 `json.Number` 失败，新访客统计永久失真
- **表现/触发**：生产链路 `decodeJSONUseNumber` 使 `obj["ts"]` 为 `json.Number`，`checkNewVisitor` 断言 `float64` 恒失败 → `ts=0` → 日期恒为 `1970-01-01`；设备首次访问后每天都被判老访客，DAU/NewUV/Trend.new_uv 归零。单测直接传 `float64` 故未发现。
- **原因**：`UseNumber` 防精度丢失的改动未同步下游类型断言；`dwm_wide.go` 已有 `parseInt64Value` 可复用。
- **模块/位置**：`qlink-server/internal/streamer/dwd.go:22-26,183-213`；`internal/streamer/dwm_wide.go:131-148`；`internal/streamer/dwd_test.go:148,164`。
- **修复**：改用 `parseInt64Value(obj["ts"])`，`ts<=0` 回退处理时间；补充从 `process()` 入口传入真实毫秒 ts、跨日再次访问应 `is_new=1` 的测试。
- **验收**：连续两日投递同 `udid` 不同 `ts`，DWD `is_new` 依次为 1、1；同日重复为 0。

### P0-9 DWS 10s 窗口跨 flush 拆分 + `ReplacingMergeTree(ts)` 版本非确定性 → PV/UV 丢数
- **表现/触发**：10s ticker 未与 epoch 10s 桶对齐；同一 10s 事件桶内、9 维度相同的事件若落入两次 flush，会产生两行 `ORDER BY` 键相同但 `ts`（各批首条 `VisitTime`）不同的行；`FINAL` 按最大 `ts` 替换而非累加，前一批 PV/UV 丢失。`StatsKey` 不含 `accountNo`，异常/迁移数据还会跨账号混算。
- **原因**：把窗口去重建模为“每 10s 桶一行 + 非确定性首事件毫秒时间戳作版本”。
- **模块/位置**：`qlink-server/internal/streamer/dws.go:139-151,176-194,218-253,284-303`；`internal/streamer/model.go:52-73`；`sql/clickhouse/visit_stats.sql:29-31`。
- **修复**：写入 `ts` 设为 `key.WindowBucket`（与 `start_time` 一一对应的确定性版本）；或改用 `SummingMergeTree(sum(pv),sum(uv))` 且 `ORDER BY` 包含 `account_no`；保证同一事件桶只在窗口闭合后 flush 一次。
- **验收**：构造同 10s 桶内相隔 9s 的两条事件并强制分两次 flush，`SELECT sum(pv) FROM visit_stats FINAL` 为 2；重放同批仍为 2。

### P0-10 CSV 导出前后端双重断裂
- **表现/触发**：有数据时 `ExportCSV` 必报 `ColumnConverterError: From: UInt64`（表列为 `UInt64`，扫描目标为 `int32`）；即使修复扫描，后端输出裸 CSV 文本，前端 `request.ts` 按 JSON 解析后判断 `res.code === 0` 永远为 false，不触发下载；无起止时间时 `$3/$4` 为空串也会报错。
- **原因**：字段类型与 schema 不对齐；CSV 响应契约未统一；时间参数无默认值/校验。
- **模块/位置**：`qlink-server/internal/data/service/dashboard_service.go:293-324`；`internal/data/controller/visit_stats.go:220-254`；`sql/clickhouse/visit_stats.sql:15,23-24`；`qlink-web/src/utils/request.ts:46-54,70-90`、`ShortChainEchart.vue:253-267`。
- **修复**：扫描 `uint64` 或 SQL 层 `toInt64`；统一契约（推荐后端返回 `{"code":0,"data":"<csv文本>"}` 或前端 `responseType:'blob'` 直接下载）；默认近 30 天并校验 `YYYYMMDD`；去掉重复 BOM，`URL.revokeObjectURL` 延迟到下载后。
- **验收**：点击导出得到含正确表头/中文、Excel 可打开的 CSV；空结果与缺省时间均成功。

### P0-11 限流键可被伪造 `X-Forwarded-For` 单请求绕过
- **表现/触发**：每次请求带不同 `X-Forwarded-For` 即可获得全新桶，网关 5000/10s、登录 10/60s、上传 10/60s、验密 10/60s 全部失效；验证码键 `MD5(c.ClientIP()+UA)` 同样可轮换绕过。
- **原因**：`gin v1.12.0` 默认 `TrustedCIDRs = 0.0.0.0/0, ::/0`，全仓库无 `SetTrustedProxies`；`c.ClientIP()` 取 XFF 最左侧客户端可控值。
- **模块/位置**：`qlink-server/internal/common/middleware/ratelimit.go:113-125,156-174,195-210`；`cmd/gateway/main.go:55-63`；`cmd/account/main.go:181,207-215`；`cmd/link/main.go:153,174-176`；`internal/account/controller/account.go:172,202`。
- **修复**：所有 Gin 引擎显式 `SetTrustedProxies([]string{"127.0.0.1","::1","<docker网桥CIDR>"})`；或入口 nginx 无条件覆盖 `X-Real-IP $remote_addr`、`X-Forwarded-For $remote_addr` 并 `r.TrustedPlatform = "X-Real-IP"`；直连内网服务用 `c.RemoteIP()`。
- **验收**：连续 11 次登录且每次变化 XFF，第 11 次返回 429；经 nginx 同真实 IP 计数正确累加。

### P0-12 OAuth 回调把 JWT 拼入 URL 且 `redirect` 未校验（开放重定向 + 令牌泄露）
- **表现/触发**：配置任一 `OAUTH_*` provider 后，`/api/account/v1/oauth/:provider/login?redirect=https://attacker.example/cb` 完成 OAuth 登录会 302 到攻击者域名并带 `?token=<JWT>`；token 同时进入 gin 日志、浏览器历史与 Referer。
- **原因**：`redirect` 原样存 Redis state；回调用重定向传 token 而非一次性 code / HttpOnly Cookie。
- **模块/位置**：`qlink-server/internal/account/controller/oauth.go:41-46,128-143`；`internal/account/service/oauth_service.go:193-208`；`cmd/account/main.go:181`。
- **修复**：`redirect` 仅允许同源相对路径（无 scheme/host、不以 `//` 开头），否则回退 `SuccessURL`；回调改签一次性短时 code 由前端 POST 换 token，或 `HttpOnly; Secure; SameSite=Lax` Cookie；响应加 `Referrer-Policy: no-referrer`，日志禁止记录 query 中的 token。
- **验收**：外部 redirect 不跳出同源；`Location` 与日志均无 `token=`；OAuth 登录仍可用。

### P0-13 `Reduce` 扣减与 `traffic_task` 落库非原子，并发同 bizId 配额漏扣/超发
- **表现/触发**：同 `bizId` 两个并发 `Reduce` 均通过预查询并各自 `day_used+1`，只有一个 `Create(&task)` 成功（`uk_biz_id` 全局唯一），失败者已扣的 `day_used` 无回滚也无延迟消息，永久多扣；不同 bizId 并发时 `day_used` 可超过 `day_limit`。
- **原因**：幂等检查、批量重置、条件自增、插入 task、写 Redis、发延迟消息分属独立自动提交语句，无事务/分布式锁。
- **模块/位置**：`qlink-server/internal/account/service/traffic_service.go:55-196`（`:65-78,154-174`）；`sql/01_aqicloud_account.sql:101-113`。
- **修复**：单事务内先插入 `traffic_task` 占位 LOCK（唯一键冲突按幂等成功处理），再执行带 `expired_date >= today` 的条件 `day_used+1`；事务提交后再发延迟消息与刷缓存。
- **验收**：20 goroutine 同 bizId 并发 `Reduce`，`day_used` 仅 +1、task 仅 1 条；不同 bizId 并发压测 `day_used <= day_limit` 恒成立。

### P0-14 流量回滚（退款）非原子且忽略影响行数，可重复退流量
- **表现/触发**：延迟消息先 `UPDATE day_used = day_used - 1`，再单独 `UPDATE lock_state='CANCEL'`；第二步失败或副本并发消费均会重复 `-1`；`RowsAffected==0` 仍置 CANCEL 并 `Incr` Redis（key 不存在时创建无 TTL 永久键）。
- **原因**：扣减与状态机跃迁未在同一事务通过 `WHERE lock_state='LOCK'` 原子完成。
- **模块/位置**：`qlink-server/internal/account/service/traffic_service.go:409-456`（`:428-445,449-452`）。
- **修复**：单事务先 `UPDATE traffic_task SET lock_state='CANCEL' WHERE id=? AND lock_state='LOCK'`，仅 `RowsAffected==1` 才回滚 `day_used`；Redis 改为 `DEL` 让下次按 DB 重算，或带 TTL 的 Lua 安全增减。
- **验收**：并发投递同一 `TRAFFIC_USED` 10 次及人为第二步失败后重试，`day_used` 恰好回退 1；无无 TTL 的配额缓存键。

---

## 二、P1 缺陷（31 项）

### P1-1 双表异步写入独立碰撞处理，产生 C/B 表短码不一致，软删同码进 DLQ
- **表现/触发**：`add.link` 与 `add.mapping` 两个消费者各自查重/换码，任一表存在同码而另一表不存在时生成不同 code，出现“可跳转但列表不可见”或反之；`uk_code` 覆盖 `del=1` 行，而查重条件 `del=0`，命中历史软删行时 INSERT 报唯一键错误并固定重试进 DLQ；`ReconcileLinkTables` 对缺失映射行 `continue` 不补建。
- **位置**：`internal/link/config/rabbitmq.go:21-31`；`internal/link/service/short_link_service.go:80-129,139-153,188-190,226-259,645-720`；`sql/02_aqicloud_link_0.sql:49,108`。
- **修复**：引入统一短码占用表 `short_code_registry` 或同库事务写两表；查重去掉 `del=0` 与唯一索引对齐，1062 映射为 `errCodeCollision`；补偿任务双向补建缺行并每分片独立重置 `checked`。
- **验收**：注入一侧碰撞验证不产生孤儿短链；预置 `del=1` 同码后自动换码成功而非 DLQ；缺行补偿后两表 code 集合一致。

### P1-2 MQ 换码未反馈给用户，100s 代码锁导致跨账号碰撞全部进 DLQ
- **表现/触发**：`Add` 在发布 MQ 前返回 code，消费者若碰撞换码，用户拿到旧码 404；`acquireCodeLock` TTL=100s 且成功后不释放，A/B 两账号碰撞时 B 的 2s/10s/60s 退避（累计 72s）全在 100s 锁期内，最终进 DLQ。
- **位置**：`internal/link/controller/short_link.go:136-158,196-200,542-563`；`internal/link/service/short_link_service.go:80-129,411-431`；`internal/common/mq/rabbitmq.go:38-47,245-279`。
- **修复**：同步占位确定最终 code 后再返回，或消息带 `requestId` 由结果缓存/回调回传最终码；锁改短 TTL + Lua 原子释放（`if get==ARGV[1] then del`），锁值含 messageId；碰撞退避加抖动。
- **验收**：A/B 两账号人为同码碰撞，两者最终均成功且返回码=落库码，DLQ 无新增。

### P1-3 缓存 aside“先 DEL 后写”竞态与失效失败被忽略，已删/已禁用链接最长 10 分钟仍跳转
- **表现/触发**：Dispatch 回源读到 ACTIVE → 此时 Del/Status/Update 更新 DB 并 DEL 缓存（缓存尚不存在）→ Dispatch 再把旧 ACTIVE `HSET` 进 Redis（TTL 10min）；且所有 DEL 错误均未检查。
- **位置**：`internal/link/controller/link_api.go:191-251,310-326`；`internal/link/service/short_link_service.go:286-290,365-369`；`internal/link/controller/short_link.go:456-459`；`internal/link/controller/batch.go:167-169`。
- **修复**：写缓存前用 Lua fencing 校验 `gmt_modified`/版本号（或 double-delete + 延迟二次 DEL）；DEL 失败重试并发补偿事件/告警；TTL 加 10%～20% 随机抖动；`HSET` 时 `HDEL nf` 清负缓存。
- **验收**：并发交错 Dispatch 与 Del，断言后续不再 302；注入 Redis DEL 失败有重试/告警。

### P1-4 bcrypt 72 字节限制导致超长密码被静默丢弃，短链变成无密码公开访问
- **表现/触发**：创建/更新 >72 字节 `password` 时 `bcrypt.GenerateFromPassword` 返回 `ErrPasswordTooLong`，代码仅打日志，新建落空密码、更新跳过密码，API 却返回成功。
- **位置**：`internal/link/service/short_link_service.go:163-171,345-352`；`internal/link/controller/short_link.go:74-78,366-378`。
- **修复**：入口校验 `len(password)<=72` 并明确报错，或对新密码采用 `sha256->hex->bcrypt`（带前缀标识兼容存量）；消费者 bcrypt 失败必须返回错误触发 MQ 重试/DLQ，绝不静默落空密码。
- **验收**：73 字节密码提交被拒或落库后仍跳 `/preview`；更新失败不清除原密码。

### P1-5 流量配额 Redis 键语义在 link 与 account 两侧相反，预检既不能限流又会误封账号
- **表现/触发**：`TrafficService.Reduce` 把 `lock:traffic:day_total:{accountNo}` 设为**剩余额度**（`remaining-1`），而 `checkTrafficQuota` 把它当**已用计数** `DECR`，`<0` 即拒绝。额度耗尽后连续 100+ 次 Add 会把键减到 -1，即使购买新包，只要键未过期（固定 86400s 而非对齐次日零点）用户 Add 仍被拒绝；`Reduce` 成功后 `SET remaining` 又使预检几乎失效。
- **位置**：`internal/link/controller/short_link.go:130-134,187-191,565-591`；`internal/account/service/traffic_service.go:176-180,311,447-452,502-503`；`internal/common/constant/redis_key.go:33-35,67-70`。
- **修复**：拆分 `lock:traffic:day_remain:{accountNo}`（account 维护剩余量，TTL 对齐当日剩余秒数）与 `ratelimit:link:add:{accountNo}`（link 独立限流桶）；`checkTrafficQuota` 只读或 Lua 原子预扣；发布失败按同一语义回滚。
- **验收**：日限 5，并发 20 次 Add，`day_used` 与短链数均 ≤5；耗尽后充值立即成功。

### P1-6 AB 会话一致性与权重分布缺陷
- **表现/触发**：`SessionID=md5(ip:ua:abTestID:YYYY-MM-DD)`，同 NAT+UA 全部分到同一变体，跨天换会话；`SelectVariant` 用 sessionID 字符码之和作 PRNG 种子（有效熵约 8bit），权重偏差严重；`rng.Intn(100)` 仅 100 桶，不支持 <1% 权重；`Create` 不校验权重非负与总和=100，全 0 或不足时全落 `variants[0]`。
- **位置**：`internal/link/repository/abtesting_repo.go:103-107,122-129,131-161`；`internal/link/service/abtesting_service.go:86-111`；`internal/link/request/abtesting.go:17-23`。
- **修复**：服务端下发签名 Cookie `qlink_ab_sid` 并持久化到 Redis，IP+UA 兜底，TTL 与实验周期一致；用 `sha256(sessionID+":"+abTestID)` 字节构造 uint64 种子或取模万分比加权；校验权重非负且总和=100。
- **验收**：10 万次不同 sessionID 下 50/50 与 90/10 偏差 <1%；同 Cookie 跨天命中同一变体；权重和≠100 被拒。

### P1-7 过期时间解析为 UTC，与 Asia/Shanghai 部署产生 8 小时偏移
- **表现/触发**：前端本地时间 `expired:"2026-12-31 23:59:59"` 被 `time.Parse` 按 UTC 解析，实际到期为北京时间次日 07:59:59；缓存与 DB 一致地保存错误绝对时刻。
- **位置**：`internal/link/service/short_link_service.go:503-536`；`cmd/link/main.go:61-63`；`Dockerfile:55-56`；`qlink-web/src/views/shortChain/components/ShortChainFound.vue:131`。
- **修复**：改 `time.ParseInLocation(..., time.Local)`；更彻底为前端发 RFC3339 带时区字符串、后端 `time.Parse(time.RFC3339, s)`。
- **验收**：`TZ=Asia/Shanghai` 下创建 `now+2min` 本地格式过期时间，2 分钟后 `GET /{code}` 返回 410。

### P1-8 Redis 去重状态先于 Kafka 落盘提交，写失败重投导致 `is_new`/UV 永久丢失
- **表现/触发**：DWD `checkNewVisitor` 在写 DWD Kafka 前 `SET` 访客日期；若 `writer.WriteMessages` 失败，重投时 Redis 已当日 → `is_new=0` 而 DWD 未产出；DWM-UV 同理丢 UV 事件。
- **位置**：`internal/streamer/dwd.go:81-106,183-213`；`internal/streamer/dwm_uv.go:67-86,99-146`。
- **修复**：仅在 Kafka 写入成功后提交 Redis 状态，或用确定性幂等键 + `SET NX` 配合消息幂等 ID 保证重投输出一致。
- **验收**：注入一次 Kafka writer 失败，恢复后重投仍产生 `is_new=1`/UV 事件且不重复计数。

### P1-9 RabbitMQ 发布无 confirm/mandatory，启动期 MQ 不可用会永久停用 MQ 功能
- **表现/触发**：`PublishJSON` 未启用 Publisher Confirm、`mandatory=false`；多处调用忽略发布错误；服务启动时 RabbitMQ 未就绪仅打印 `(MQ features disabled)` 且无重连，注册免费流量、支付流量、流量回滚静默失效直至人工重启。
- **位置**：`internal/common/mq/rabbitmq.go:73-86,149-163`；`cmd/{account,shop,link}/main.go` 启动初始化；`internal/shop/service/order_service.go:102-111`。
- **修复**：启用 `Confirm(false)` 并等待 `NotifyPublish` ack；启动失败 `log.Fatalf` 或带退避重连；发布失败向上返回并由 HTTP 回调/事务返回可重试状态。
- **验收**：停 RabbitMQ 启动 account/shop 应退出并被 supervisor 拉起；`mandatory=true` 未绑定 routing key 发布返回错误。

### P1-10 DLQ 无消费/告警/重放闭环，panic 与发布失败路径仍丢消息
- **表现/触发**：所有 `.dlq` 仅声明与写入，无消费者、监控或重放工具；`startErrorListener` 消费的是 `traffic.error.queue` 而非 `.dlq`；handler panic 直接 `Nack(false,false)` 丢消息；`publishDead` 失败仍 Ack；`publishRetry` 失败立即 requeue 热循环。
- **位置**：`internal/common/mq/rabbitmq.go:195-208,245-279`；`internal/account/listener/traffic_listener.go:15-27,47-60`。
- **修复**：DLQ 深度告警 + 重放工具；panic 走 `publishDead` 保留堆栈；`publishDead`/`publishRetry` 失败时有界退避重投而非 Ack/立即 requeue。
- **验收**：注入 handler panic，消息进入 `.dlq` 且可重放；DLQ 堆积触发告警。

### P1-11 Streamer 与 Data/Account 时区不一致，“今日”/默认区间统计偏移 8 小时
- **表现/触发**：streamer 容器 `TZ=Asia/Shanghai` 生成 `start_time`；data 与 account 未设 `TZ`（UTC），`GetDashboard` 的 `today := time.Now().Format("20060102")`、默认近 30 天、`GetAnalysis/GetGeo` 按 UTC 计算。北京时间 00:00–08:00 看到的“今日 PV/UV”实际查的是昨天分区，缓存键也按错误日期落盘。
- **位置**：`docker-compose.yml:212-218,306`；`cmd/streamer/main.go:39-46`；`cmd/data/main.go:27-42`；`internal/data/service/dashboard_service.go:23-28,50,71-74,139-144,330-335`。
- **修复**：所有服务统一注入 `TZ=Asia/Shanghai`，或从统一配置加载业务 `time.Location` 供写入、查询与缓存键共用。
- **验收**：北京时间 01:00 写入事件，Dashboard `todayPv` 包含该事件。

### P1-12 DWS ClickHouse 故障期间无限合并失败批次，且忽略单行 Append 错误
- **表现/触发**：CH 持续不可用时每 10s 把上一批 `stats` 和消息合并进新 `pending`，offset 永不提交，内存线性增长至 OOM；`batch.Append` 失败仅打日志 continue，`Send()` 成功仍提交全部 offset，静默丢行。
- **位置**：`internal/streamer/dws.go:218-253,266-303`。
- **修复**：Append 失败中止整个 batch 且不提交 offset；失败合并设消息数/字节/时长上限，超限暂停 Fetch 并告警；按分区批量 CommitMessages。
- **验收**：注入 CH 5 分钟不可用并恢复，内存有界且无 PV/UV 丢失；Append 失败时 offset 不前进。

### P1-13 60s 延迟回滚与 MQ 72s 重试窗口竞态，短链创建被永久阻断
- **表现/触发**：`handleAddCLink` 先 `reduceTraffic`（LOCK + 60s 延迟消息）再 insert `short_link`；insert 失败时 MQ 2s+10s+60s 退避（72s），60s 时延迟消息已 CANCEL 并退流量；72s 重投调 `Reduce` 因“task already canceled”报错 → 入 DLQ，短链永不创建。
- **位置**：`internal/link/service/short_link_service.go:155-158,188-196`；`internal/account/service/traffic_service.go:65-78,182-193`；`internal/common/mq/rabbitmq.go:38-47`。
- **修复**：延迟回滚窗口显著大于 MQ 全部重试耗时（5～10 分钟）；或 `Reduce` 对 CANCEL 终态允许同 bizId 重新开启新 LOCK 并重发延迟消息；insert 失败主动快速补偿。
- **验收**：insert 前注入 65s 故障，恢复后短链成功创建且流量只扣一次。

### P1-14 删除/编辑按行号定位，列表变化后操作错行且失败无回滚
- **表现/触发**：删除第 1 条后不刷新列表再操作原第 2 条，实际作用于原第 3 条；服务端失败时前端已移除/已改标题。
- **位置**：`qlink-web/src/views/shortChain/ShortChain.vue:208,236-259,265-281`；`ShortChainMain.vue:197,203-207`。
- **修复**：以 `mappingId` 作为删除/编辑定位键；请求成功后再更新本地列表，失败回滚并提示 `res.msg`；统一 try/catch 与非 0 码处理。
- **验收**：连续删除/编辑多行（含模拟失败），每次抓包目标 ID 正确，失败行仍在列表。

### P1-15 短链列表切组/翻页旧响应覆盖
- **表现/触发**：快速切换分组或连续翻页，慢的旧请求后返回覆盖当前分组列表；此时新建短链用当前 groupId 提交但显示旧组数据。
- **位置**：`qlink-web/src/views/shortChain/ShortChain.vue:152-161,195-230,316-330`（对比 `ShortChainEchart.vue:167-178` 已有 `overviewSeq`）。
- **修复**：增加 `listSeq`/`AbortController`，仅最新请求可写列表，切组/分页取消在途请求。
- **验收**：DevTools 限速下快速切组 3 次，最终列表对应最后选中分组。

### P1-16 注册头像字段不匹配，且表单校验/防重/错误提示缺失
- **表现/触发**：注册上传头像成功但 `head_img` 为空；空密码/验证码、两次密码不一致也能提交；业务码 240002/250001 静默；双击重复注册。
- **原因**：前端用 `headImg`，后端 tag 为 `head_img`；`PwdCheck` 的 `rules` 未绑定 `a-form-item`，`onFinish` 只检查头像；`getRegisterData` 无 try/catch 与 submitting 锁。
- **位置**：`qlink-web/src/api/accountServer.ts:9-15,33-34`；`PwdCheck.vue:74-77,85-93,119-127`；`qlink-server/internal/account/request/account.go:4-11`。
- **修复**：改发 `head_img`；显式校验密码 6-16、两次一致、两个验证码非空；提交按钮 loading 防重；统一 `res.msg || t(...)` 提示。
- **验收**：注册后 `/api/account/v1/detail` 返回头像 URL；空字段无法提交；各错误码有提示且只发一次请求。

### P1-17 URL 安全检查结果字段不匹配，且不阻断危险 URL 创建
- **表现/触发**：检测提示不显示原因（后端 `message`，前端读 `reason`/`details`）；连续改 URL 旧结果覆盖新结果；检测不安全仍可创建。
- **位置**：`qlink-web/src/views/shortChain/components/UrlSafetyCheck.vue:48-69,83-85`、`ShortChainFound.vue:23,125-143`；`qlink-server/internal/link/vo/p3.go:22-28`、`service/p3_service.go:46-110`。
- **修复**：映射 `data.message` 到提示并展示 `ssl`/`reachable`；check 加序号；创建前调用 `safetyCheck.check()`，`safe===false` 阻止提交（或二次确认）；后端写链路强制协议校验（见 P0-5）。
- **验收**：风险 URL 显示后端原因且无法直接创建；快速改 URL 只显示最后一次结果。

### P1-18 创建/编辑短链错误处理缺失，自定义日期未选变永久链接，域名编辑无效
- **表现/触发**：选“自定义日期”但未选时间即创建，`expired` 发成 `Invalid Date`，后端 `parseExpired` 失败返回 nil → 永久有效；其他错误码无提示；创建弹窗 `finally` 无条件关闭并清空输入；编辑固定带 `domainId: defaultDomainId` 与 `domainType:'OFFICIAL'`，后端 update 事件只用 `req.Domain`，域名变更不生效。
- **位置**：`qlink-web/src/views/shortChain/components/ShortChainFound.vue:125-155`、`ShortChain.vue:241-259,288-310`；`qlink-server/internal/link/service/short_link_service.go:334-338,380-384,503-535`；`controller/short_link.go:366-377`。
- **修复**：`radioValue===2 && !dateValue` 校验拦截；`addShortChainData` 全量处理 `res.code`/异常，成功后再关弹窗；编辑透传实际 `domain`，后端 update 事件补齐 `domain`/`domainId` 并同步两表。
- **验收**：不选日期无法提交；模拟流量不足/服务器错误有提示且输入保留；编辑域名后二维码与列表同步变化。

### P1-19 统计缓存跨账号残留，小时曲线无序号保护，清空日期直接抛错
- **表现/触发**：用户 A 看板 15s 内登出/切账号 B，打开同一短链看板可能看到 A 的统计（缓存 key 无账号维度）；连续改日期 `getCurveDatas` 旧响应覆盖新小时曲线；清空日期选择器 `dateChange(null)` 中 `val.map` 抛错。
- **位置**：`qlink-web/src/api/dataServer.ts:4-21`；`src/utils/auth.ts:25-28`、`request.ts:76-86`；`ShortChainEchart.vue:138-158,380-407`。
- **修复**：缓存 key 加 `accountNo`/token 指纹并在 `expireToken`/logout 清空；`getCurveDatas` 加独立序号；`dateChange` 处理 null；修正 `disabledDate` 比较方向为基于当前选中端的 30 天窗口。
- **验收**：A/B 交替登录不串数据；限速下快速改日期曲线对应最终区间；清空日期不报错。

### P1-20 AB 测试创建与统计前后端契约不匹配
- **表现/触发**：创建测试恒 `invalid request body`；统计弹窗恒为 0/空。
- **原因**：前端提交 `shortLinkId`（code 字符串）、`isControl: boolean`，后端要求 `shortLinkCode`、`groupId`、`variants[].isControl int`；统计返回 `variants`/`winningVariant`，前端读 `totalClicks`/`conversionRate`/`variantStats`；且 `GetClickCounts` 写键带 `constant.RedisKey` 而读键未带，配置 `REDIS_KEY_PREFIX` 后统计恒 0。
- **位置**：`qlink-web/src/views/shortChain/components/AbTest.vue:180-203,309-318,351-365`；`qlink-server/internal/link/request/abtesting.go:5-33`；`vo/abtesting.go:41-53`；`repository/abtesting_repo.go:164-190`；`controller/abtesting_controller.go:24-36`。
- **修复**：前端按选中短链查 `groupId` 并发送 `shortLinkCode`+`groupId`，`isControl` 转 0/1；统计按 `variants`/`winningVariant` 计算总点击与占比；`GetClickCounts` 统一前缀；若支持编辑变体，后端 `UpdateABTestRequest` 增加 `Variants` 并事务更新+失效缓存，否则前端禁用编辑。
- **验收**：创建 2 变体返回 `code:0`；设置 `REDIS_KEY_PREFIX=qlink:` 后点击统计正确；编辑变体跳转生效。

### P1-21 非 0 业务码缺少统一提示，多处静默失败
- **表现/触发**：后端返回 `{code:-1,msg}`（HTTP 200）时拦截器直接放行，多个页面静默无提示或假成功。
- **位置**：`qlink-web/src/utils/request.ts:70-90`；`ShortChain.vue:307-309`、`ShortChainMenu.vue:62-67,80-83`、`Personal.vue:89-99,114-130,170-189`、`ApiToken.vue:116-128`。
- **修复**：拦截器统一 `if (body.code !== 0) message.error(body.msg || ERROR_MSG_MAP[code] || t('common.requestFailed'))` 并 `Promise.reject`；需自定义处理的调用方用 `silentBizCodes` 白名单。
- **验收**：任意接口返回 `code:-1` 均有可读提示，且不重复弹窗。

### P1-22 `RPC_TOKEN` 默认值与启动校验不完整
- **表现/触发**：`defaultRPCToken` 内置占位串；account 用 `getEnv("RPC_TOKEN", default)` 却从未调用 `ValidateRPCToken()`，link 仅告警继续启动；仓库 compose 硬编码默认占位 token。生产 `.env` 若漏配（**需生产复核**），任何知道源码常量者可调用 `/api/traffic/v1/reduce`、`/confirm`、`/api/link/v1/check`。
- **位置**：`internal/common/middleware/rpc_token.go:12,31-37`；`cmd/account/main.go:54,220-221`；`cmd/link/main.go:43-45,58,171`；`docker-compose.yml:187`。
- **修复**：移除默认占位值；所有挂载 `RpcTokenMiddleware` 的服务启动时 `ValidateRPCToken()` 失败即 `log.Fatalf`；中间件拒绝空/默认 token；轮换生产 token。
- **验收**：未设置或默认占位 token 启动 account/link 非 0 退出；默认串调用 reduce 被拒绝。

### P1-23 RPC 鉴权失败返回 HTTP 200 + `code:-1`，错误码与状态不一致
- **表现/触发**：未授权 RPC 调用在网关/监控中显示为成功；同时 RPC 客户端忽略 JSON 解码错误、仅判 `Code==0`，若单独改服务端为 401 会误判成功。
- **位置**：`internal/common/middleware/rpc_token.go:21-23`；`internal/common/response/json_data.go:43-45`；`internal/common/enums/biz_code.go:77`；`internal/link/service/short_link_service.go:459-463,493-500`。
- **修复**：返回 `http.StatusUnauthorized` + `{code:500301,data:null,msg:"unauthorized"}`；客户端同时校验 `resp.StatusCode==200` 且 JSON 解码无错误，否则返回 false。
- **验收**：无 token 调 reduce → HTTP 401、`code=500301`；链路侧不误扣/误确认。

### P1-24 全服务 `/health` 无条件 200 且无就绪检查，故障时出现“半死”状态
- **表现/触发**：Redis/MySQL/ClickHouse/RabbitMQ 故障或消费者退出时进程仍存活、Docker HEALTHCHECK 仍 healthy，网关持续把流量打向失效后端。
- **位置**：`internal/common/middleware/health.go:17-30`；各 `cmd/*/main.go` 的 `/health` 注册；`internal/link/controller/link_api.go`（消费者启动）；`cmd/streamer/main.go:114-117`。
- **修复**：拆分 `/livez` 与 `/readyz`（Ping MySQL/Redis/CH、检查 RabbitMQ/Kafka/RustFS），未就绪 503；HEALTHCHECK 改 `/readyz`；网关增加上游健康摘除/熔断。
- **验收**：停 MySQL 或 RabbitMQ → `/readyz` 503 且容器 unhealthy，`/livez` 200；恢复后回到 200。

### P1-25 Gin 运行于 Debug 模式，panic 日志打印未脱敏的 `token`/`rpc-token`
- **表现/触发**：各服务未 `gin.SetMode(gin.ReleaseMode)`，Gin Recovery 仅掩码 `Authorization`，任一 panic 会把 `token`/`rpc-token`/`request-token` 头原文写入日志；启动打印完整路由调试信息。
- **位置**：各 `cmd/*/main.go` 的 `gin.New()`/`gin.Default()` 初始化；`internal/common/interceptor/login.go`（认证头名称）。
- **修复**：公共初始化设 `gin.SetMode(gin.ReleaseMode)` 且生产 `GIN_MODE=release`；自定义 Recovery 脱敏 `token`/`rpc-token`/`request-token`/`Cookie` 并输出 traceID。
- **验收**：带有效 token 触发受控 panic，日志不出现 token；无 `[GIN-debug]`。

### P1-26 SMS 验证码默认以明文写入日志
- **表现/触发**：`LogProvider.Send` 直接 `log.Printf("[SMS-DEV] phone=%s ... params=%v")`，`params` 含 6 位验证码；`SMS_PROVIDER` 默认为 log，未知 provider 静默回退到 log（**生产实际配置需复核**）。
- **位置**：`internal/common/sms/sms.go:20-23,41-48,67-71,74-92`；`internal/account/service/notify_service.go:65-75`；`cmd/account/main.go:97-105`。
- **修复**：生产模式（`APP_ENV=prod`）`SMS_PROVIDER` 必须为已实现 provider，否则启动失败；LogProvider 仅开发可用并掩码手机号与验证码；移除桩函数 `params` 日志。
- **验收**：请求发送验证码后容器日志无 6 位验证码明文；`APP_ENV=prod SMS_PROVIDER=log` 启动失败。

### P1-27 内部错误原文直接返回客户端
- **表现/触发**：`response.BuildError(err.Error())` 广泛透传 Redis/ClickHouse/支付渠道错误原文，可能泄露内部地址、SQL 片段与驱动细节。
- **位置**：`internal/common/response/json_data.go:28-30,43-45`；`internal/account/controller/account.go:44,65,82,174,180,209,233`；`internal/data/controller/visit_stats.go` 多处；`internal/shop/controller/{order,product}.go`。
- **修复**：统一错误分类与对外脱敏：已知业务错误映射 `enums.BizCodeEnum`；未知错误服务端带 traceID 记录，客户端只收通用消息与关联 ID；内部错误 HTTP 改为 500 且仍保持 `{code,data,msg}` 结构。
- **验收**：断开 Redis/ClickHouse 后调用相关接口，响应不含主机名、SQL、驱动错误或堆栈；服务端可按 traceID 查完整错误。

### P1-28 网关全局限流无本地兜底且阈值口径与实现冲突
- **表现/触发**：注释“5000 req/s per IP, 10s sliding window / Falls back to local limiter”与实现不符：Lua 把 5000 当作整个 10s 窗口上限（≈500 req/s）；Redis 故障直接 `c.Next()` fail-open，无本地限流。
- **位置**：`cmd/gateway/main.go:61-63`；`internal/common/middleware/ratelimit.go:59-125,130-175`。
- **修复**：统一配额口径；Redis 错误降级到 `LocalRateLimiter`（敏感路径 fail-closed）并打点告警；关闭时 `localLimiter.Close()`。
- **验收**：停 Redis 压测仍出现 429；Redis 正常时 10s 放行数与配置一致。

### P1-29 Prometheus `route` 标签使用未匹配原始路径，存在高基数内存增长；`/metrics` 暴露无鉴权
- **表现/触发**：`FullPath()==""` 时用 `c.Request.URL.Path` 作 label，大量随机 404 路径产生无界时间序列导致 OOM；`/metrics` 在网关先于 CORS/限流注册，且所有服务无鉴权/无限流暴露。
- **位置**：`internal/common/telemetry/telemetry.go:175-189,223-237`；`cmd/gateway/main.go:57-63`；各服务 `r.GET("/metrics", ...)`。
- **修复**：`FullPath()==""` 统一 `"unmatched"`（原始路径仅采样日志）；`/metrics` 绑定内网监听或 nginx 限制来源/增加鉴权；访问日志按等级采样与轮转。
- **验收**：10000 条随机 404 后时间序列数常量级；公网访问 `/metrics` 被拒绝。

### P1-30 网关无健康摘除/故障转移，上游 Transport 缺少连接与握手超时
- **表现/触发**：上游地址静态配置，无 `ErrorHandler`/重试/熔断/摘除；共享 `transport` 未设 `DialContext`、`TLSHandshakeTimeout`、`ResponseHeaderTimeout`，上游黑洞时 goroutine 可长期挂死；`registry` 包为进程内死代码，网关从不读取。
- **位置**：`cmd/gateway/main.go:25-31,39-44,88-116`；`internal/common/registry/registry.go:23-24,88-96,139-157`；`internal/common/config/http.go:14,19-28`。
- **修复**：设置 `DialContext 3s`、`TLSHandshakeTimeout 5s`、`ResponseHeaderTimeout 30s`；增加上游健康检查或真实共享注册中心，故障摘除/故障转移；`proxy.ErrorHandler` 返回统一 JSON 502/503；接入或移除 `registry` 死代码。
- **验收**：上游不可达时网关在预期超时内返回统一 503，goroutine 不持续上涨。

### P1-31 OAuth 路由在 `CorsMiddleware` 挂载之前注册；Vite dev `allowedHosts:true` 可被 DNS rebinding 利用
- **表现/触发**：Gin `r.Use()` 只作用于之后注册的路由，`cmd/account/main.go:189-191` 的 OAuth 路由先于 194 行 CORS 中间件，预检返回 404/405；`vite.config.ts` 设 `host:'0.0.0.0'`、`allowedHosts:true` 且直连内网 8001/8006，开发机可被 DNS rebinding 借代理访问内网服务。
- **位置**：`cmd/account/main.go:181-197`；`cmd/gateway/main.go:57-63`；`qlink-web/vite.config.ts:37-65`。
- **修复**：所有全局 `r.Use()` 紧随 Recovery/Telemetry 之后、在任何路由注册前；`/metrics` 单独内网绑定；Vite 默认 `host:'127.0.0.1'`、`allowedHosts` 显式白名单、所有 `/xxx-server` 统一走网关 8888。
- **验收**：白名单 Origin 的 `OPTIONS /api/account/v1/oauth/providers` 返回 204+ACAO；`Host: evil.example` 请求 Vite 返回 403。

---

## 三、P2 缺陷（25 项，边界/健壮性/体验）

| 编号 | 标题 | 表现/原因 | 模块与位置 | 修复方案 |
|---|---|---|---|---|
| P2-1 | 状态机边界不一致 | `VerifyPassword` 未检查 INACTIVE，禁用带密码链仍可拿到 URL；Preview 不拒绝 LOCK/INACTIVE 且缓存命中缺 `title/created_at`；`isExpiredUnix`（`>`）与 DB（`Before`）有 1s 差异；密码验证绕过 AB | `internal/link/controller/link_public.go:60-80,92-121,146-164`、`link_api.go:167-178,253-264,282-291`、`service/short_link_service.go:598-610` | 抽 `ResolveLinkState` 统一 Dispatch/Preview/VerifyPassword；补 INACTIVE 校验；扩充缓存字段或 Preview 回源补齐；密码验证后接入 AB |
| P2-2 | 定时任务无跨实例锁、补偿全局封顶且可能误删活链 | 多副本重复执行；`checked < maxRows` 跨所有分片共享导致后表永不扫描；`r.Del=0,m.Del=1` 反向删除 `short_link` | `cmd/link/main.go:255-267`、`internal/common/scheduler/scheduler.go:68-93`、`internal/link/service/short_link_service.go:582-640,645-720` | Redis `SET lock:sched:{name} NX EX`；每表独立计数/游标；`del` 冲突以 `short_link` 为准或按 `gmt_modified` 较新者 |
| P2-3 | 跳转热路径无限流；限流 Lua member 碰撞；local cleanup 竞态 | `GET /:code` 无 IP 限流；`now..'-'..math.random(100000)` 同毫秒碰撞导致计数偏小；cleanup 与 allow 并发误删桶；时钟回拨停滞 | `cmd/link/main.go:161-176`、`internal/common/middleware/ratelimit.go:43-50,90-99,148,189` | Dispatch 加分布式 IP 限流；member 用 UUID/递增序列；Delete 前在锁内二次校验；`elapsed<=0` 仍更新 `lastRefill` |
| P2-4 | 状态切换与批量删除双表同步边界 | `Status` 省略 `groupId` 时映射表不更新直到补偿；先 UPDATE 再 SELECT 判存在；批量删先发 MQ 再同步删映射，两侧失败表现不一致 | `internal/link/controller/short_link.go:427-454`、`batch.go:86-104,145-165` | 从 `short_link` 行查回 `group_id` 路由映射表并用 `RowsAffected` 判存在；批量删统一顺序并保证幂等补偿 |
| P2-5 | 更新接口无法清空密码/过期时间/域名 | 仅非空时更新，传 `""`/`null` 无法移除密码、恢复永久或清空域名；非法 domain 静默忽略 | `internal/link/service/short_link_service.go:330-355,376-393`、`controller/short_link.go:366-378` | 用指针/`clearFields` 区分未传与清空；非法 domain 明确报错 |
| P2-6 | `PageRecord` 分页乘积整数溢出绕过 1000 上限 | `page*size` 在 64 位溢出后变小正数/负数绕过限制，`(page-1)*size` 异常传入 ClickHouse | `internal/data/service/visit_stats_service.go:26-29,37-42`、`controller/visit_stats.go:35-44` | 分别限制 `page<=1000,size<=100`，`int64` 乘法并检查 `offset+size<=1000` |
| P2-7 | Trend 的 HOUR/MINUTE/WEEK 维度边界 | HOUR 忽略 `endTime`；MINUTE `toString(toMinute(start_time))` 仅 0–59 跨小时合并；WEEK 用 `toYear` 非 `toISOYear` | `internal/data/service/visit_stats_service.go:100-143` | HOUR 加上界；MINUTE 用 `toStartOfMinute`；WEEK 用 `toISOYear` |
| P2-8 | 导出安全与异常处理缺口 | 无时间默认值/格式校验；`LIMIT 10000` 静默截断；文件名未过滤 CRLF；`writer.Write` 错误未查；CSV 公式注入 | `internal/data/service/dashboard_service.go:293-324`、`controller/visit_stats.go:233-254` | 校验日期、超限明确提示或流式导出、文件名白名单、检查 `writer.Error()`、危险前缀加 `'` |
| P2-9 | `GetAnalysis` 吞掉 6 个查询错误并缓存残缺结果 | 错误被 `if err == nil` 忽略，空列表写缓存 60s | `internal/data/service/dashboard_service.go:146-156,170-287` | 任一查询失败返回错误且不写缓存，或显式标注降级字段 |
| P2-10 | `GetDashboard` DailyTrend 忽略请求 `startTime` | 硬编码近 7 天，查询历史区间趋势为空，长区间只覆盖最后 7 天 | `internal/data/service/dashboard_service.go:98-124` | `trendStart = max(startTime, min(endTime, today-7))` 或直接用请求区间按数据量选粒度 |
| P2-11 | 资源/连接泄漏与有界性隐患 | `NewGormDB` 带超时但无调用者，多个服务裸拼 DSN 无读超时；streamer 漏关 `cacheRdb`；link Kafka producer/`visitCh` 关停未排空；`traffic_task` 无清理且 `DeleteExpireTraffic` 可能删有 LOCK 引用的包；RabbitMQ 无 QoS；Kafka `StartOffset: LastOffset` | `internal/common/config/mysql.go:14-40`、`cmd/{account,link,shop,streamer}/main.go`、`internal/common/mq/rabbitmq.go:174`、`internal/streamer/dwd.go:51` 等 | 统一走 `NewGormDB`；关停排空/关闭全部客户端；按保留期清理终态 task；`channel.Qos(100,0,false)`；新 group 用 `FirstOffset` |
| P2-12 | DWM-UV 毒丸消息阻塞分区 + Kafka `RequireOne` | 解析失败一律不提交 offset、1s 重试，单条畸形消息阻塞分区；writer `RequiredAcks: RequireOne` 未复制即宕机丢消息 | `internal/streamer/dwm_uv.go:67-73`、`internal/streamer/{dwd,dwm_wide,dwm_uv}.go`、`internal/common/mq/kafka.go:25` | 区分可重试与永久错误，后者记录并 commit；关键统计链路改 `RequireAll` + `MinISR` |
| P2-13 | 前端状态切换/批量删除/分组弹窗缺防重与失败回滚 | `a-switch` 无 loading 双击并发；批量删后传 ref 对象而非页码；分组名不 trim、先关弹窗再刷新 | `ShortChainMain.vue:262-279`、`ShortChain.vue:316-320`、`ShortChainGroupPop.vue:42-53`、`ShortChainMenu.vue:69-76` | 请求期间禁用控件；传 `Number(shortChainPagination.value)`；按 `mappingId` 定位；await 成功后再关弹窗/刷新 |
| P2-14 | 次要前后端字段契约不一致 | ApiToken 读 `maskedToken/createTime` 而后端返回 `token/createdAt`；BrandConfig 用 `themeColor` 而后端 `primaryColor`；操作日志筛选 `ADD/UPDATE/DELETE` 而实际 `link:create`；滥用举报 `contact` 后端丢弃；域名管理发送 8 个后端不识别字段 | `qlink-web/src/views/personal/components/ApiToken.vue:24-35,101-106`、BrandConfig、OperationLog、AbuseReport、DomainManagement；对照 `internal/account/vo/api_token.go:5-12`、`internal/link/request/p3.go`、`internal/link/service/operation_log_service.go:39-41`、`controller/domain.go:103-108` | 逐项对齐字段名/枚举，删除无效表单项或后端补字段 |
| P2-15 | 二维码/复制/下载边界 | 二维码 `lock` 关闭后依赖全局 click 复位，第二次点击只关闭不切换；`QRCode.toCanvas` 无 catch；非安全上下文 `navigator.clipboard` 失败无降级；`execCommand` 忽略返回值；`URL.revokeObjectURL` 紧跟 click | `ShortChainMain.vue:160-195`、`ApiToken.vue:167-174`、`ShortChainEditPop.vue:81-93`、`ShortChainEchart.vue:261-266` | 用 `mappingId` 管理二维码弹层与锁；catch QR 异常；复制加 textarea 降级并判返回值；延迟 revoke |
| P2-16 | 编辑弹窗原链接/短链标签颠倒 | `data.editURL`（原始 URL）标为“正在编辑的短链”，`data.linkUrl`（短链）标为“原始链接” | `qlink-web/src/views/shortChain/components/ShortChainEditPop.vue:14-26,73-78` | 交换模板变量或赋值 |
| P2-17 | 上传 action 未使用 API 基址 | 硬编码 `/account-server/api/account/v1/upload`，与 `VITE_API_BASE_URL` 不一致；`UserInfo.vue` 未检查上传 `code` 即更新 | `UploadUserAvatar.vue:12`、`UserInfo.vue:14,148-168`、`src/utils/request.ts:19` | action 由统一 host 拼接；按 `res.code` 分支提示 |
| P2-18 | i18n/日期边界 | 会员等级硬编码中文；`SHORT_LINK_STATE` 模块初始化时 `t()` 语言切换不更新；自定义日期 `Invalid Date`；访问记录空字段渲染 `中国-undefined-undefined` | `src/constants/authLevel.ts:15-21`、`ShortChain.vue:51-54`、`ShortChainFound.vue:131`、`AccessRecords.vue:54-55` | 模板 computed 调 `t()`；空值用 `-`；日期显式解析 |
| P2-19 | PayPage 100ms 定时器未在卸载时清理 | 下单后立刻离开页面，100ms/300ms 后仍启动轮询；`QRCode.toCanvas` 无 catch | `qlink-web/src/views/payPage/PayPage.vue:196,199,240-244,262-268` | 收集所有 timeout ID 在 unmount 统一清理；QR Promise 加 catch |
| P2-20 | 健康检查构建版本 ldflags 注入路径错误 | `Dockerfile:36` 注入 `-X main.version=...`，但变量声明在 `internal/common/middleware/health.go`，`/health` 恒 `dev/unknown`；对外暴露 `goVersion` | `Dockerfile:36`、`internal/common/middleware/health.go:11-15,27` | 改 `-X github.com/aqi/qlink-server/internal/common/middleware.Version=...`；移除 `goVersion` |
| P2-21 | `RustFSStorage` 并发重置 `sync.Once` 数据竞争 | 并发 Upload 且 `bucketErr!=nil` 时直接 `s.once = sync.Once{}` 并读写 `bucketErr` 无互斥 | `internal/common/storage/storage.go:125,185-191` | 用独立 `sync.Mutex` 保护重试与 `bucketErr`，避免重置 `sync.Once` |
| P2-22 | 无日志轮转与 local 上传目录清理 | 每请求两条日志、无 `logging` 轮转配置；`STORAGE_TYPE=local` 时 `ListObjects` 返回 nil，`/data/uploads` 无清理 | `internal/common/telemetry/telemetry.go:236-237`、各 `cmd/*/main.go`、`internal/common/storage/storage.go:76-79` | 容器配置 `max-size/max-file` 或 logrotate；local 存储补孤儿清理与容量上限 |
| P2-23 | 环境变量默认值与生产运行模式不安全 | compose 对 DB/MQ/RustFS/CH 凭据带弱默认；`REDIS_PWD` 空默认；`util/jwt.go` 内置 `defaultJWTSecret` 且 gateway/ai/streamer 无校验；`APP_ENV` 默认 dev、OTLP 默认明文 HTTP、采样率 1.0（生产实际值需复核） | `docker-compose.yml` 多处、`cmd/*/main.go`、`internal/common/util/jwt.go:21-28`、`internal/common/telemetry/telemetry.go:112,276,299` | compose 敏感变量用 `${VAR:?required}`；集中校验 `JWT_SECRET/RPC_TOKEN/GIN_MODE=release`；生产显式 `APP_ENV=prod` |
| P2-24 | 网关代理未重写相对 `Location`；前端按 URL 子串附加 token | `stripPrefixProxy` 剥离前缀后上游相对 `Location` 跳到网关根路径；`request.ts` 用 `!includes('register')&&!includes('login')` 判断附加 token，误伤含字样路径且可能发往外部 `VITE_API_BASE_URL` | `cmd/gateway/main.go:88-116`、`internal/account/controller/oauth.go:57`、`qlink-web/src/utils/request.ts:19,32,60,63-65` | `ModifyResponse` 补回服务前缀；前端用显式 `anonymous: true` 元数据替代子串判断并校验同源 |
| P2-25 | 辅助/未挂载组件防护缺口 | `registry.HTTPHandler()` 无鉴权暴露拓扑且静态返回 UP；`alert/webhook.go` 用无超时 `http.Post` 且未校验 URL；streamer metrics server 无 recovery；`config.RunHTTPServer` 先停后台任务再 Shutdown 且 10s < `WriteTimeout=60s` | `internal/common/registry/registry.go:107-137`、`internal/common/alert/webhook.go:56,82,110`、`cmd/streamer/main.go:112-127`、`internal/common/config/http.go:37-49` | 内网绑定/鉴权；webhook 5s 超时+URL 白名单；metrics server 加 recovery；停机顺序改“摘流 → Shutdown → 停后台” |

---

## 四、已核查无问题（有效防护，不建议重复改动）

- **分片路由与短码校验**：`sharding.RouteShortLink`、`IsValidShortLinkCode`、`RouteGroupCodeMapping` 负数取模处理，所有按 code 入口均先校验，见 `internal/link/sharding/router.go:9-51` 及各 controller。
- **缓存穿透/原子写入基础**：`Dispatch` 仅对 `gorm.ErrRecordNotFound` 写 `nf=1` 负缓存（5s TTL）、DB 错误不缓存；`HSET+PEXPIRE` Lua 原子；同进程 `flightGroup.Do` 合并回源，见 `internal/link/controller/link_api.go:85-106,198-231,310-326`（剩余竞态见 P1-3）。
- **基础 IDOR（link 端点与 AB 按实验 ID）**：`findOwned`、域名 Update/Delete/Status 归属条件；AB 创建处缺口见 P0-4。
- **CORS 白名单核心逻辑**：`internal/common/middleware/cors.go:14-63` 严格 http(s) origin、精确匹配、拒绝 `*`/畸形项、非白名单 OPTIONS 403、不启用 credentials；挂载顺序缺口见 P1-31。
- **bcrypt 主逻辑、RPC 常量时间比较、token header-only 主认证链路、存储端点 SSRF 防护**：`account_service.go`、`rpc_token.go:21`、`interceptor/login.go:22-29`、`storage/s3sign.go:185-254`；缺口见 P1-4/P0-12/P1-22。
- **SQL 参数绑定**：动态列名仅来自硬编码/白名单，值均 `$n` 绑定，未发现 SQL 注入。
- **MQ DLX 退避/DLQ 基本机制、confirm 置 FINISH、连接池预算、Redis 主/cache 拆分、ClickHouse FINAL/TTL、overview 并发合并查询、referer/device 时间过滤**：核心实现存在；缺口分别见 P1-9/P1-10/P1-13/P1-5/P2-9/P2-10。

---

## 五、建议处置顺序

1. **第一批（P0，数据/资损/安全）**：P0-1 → P0-3/P0-2 → P0-4/P0-5 → P0-6/P0-7 → P0-8/P0-9/P0-10 → P0-11/P0-12 → P0-13/P0-14。
2. **第二批（P1，一致性/可用性）**：P1-1/P1-2/P1-3 → P1-5/P1-13 → P1-8/P1-9/P1-10/P1-12 → P1-14～P1-21（前端契约）→ P1-22～P1-31（基础能力）。
3. **第三批（P2）**：按发布窗口逐项收敛，优先 P2-11（资源泄漏）、P2-20/P2-21（构建/数据竞争）、P2-22/P2-23（日志与凭据）。
4. **回归门禁**：每批修复后执行 `go test ./...`、`go vet ./...`、`npm run typecheck && npm test && npm run build`；核心链路回归（含 `&` URL、支付回调、AB 归属、过期/密码/状态机、批量删除、导出、限流与日志脱敏）。
