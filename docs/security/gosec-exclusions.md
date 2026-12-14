# Gosec 门禁排除清单

> **适用范围**：主干 `Security Scan` 工作流里的 **Gosec Security Scan** 作业（`.github/workflows/security.yml`）。
> **生效方式**：该作业以 `args: -conf .gosec.json ./...` 调用 gosec ⇒ 排除规则全部来自仓根 `.gosec.json`。
> **本文档**：`.gosec.json` 的人类可读对照面。三者（配置 / 文档 / 基线）的一致性由
> `script/check-gosec-exclusions.py` 在 CI 里强制，见 §7。

## 1. 背景

主干 `Security Scan` 长期红：

- **Trivy**：9 条 HIGH 来自 `docs/` 前端依赖链 —— 已在 v5.4.3 抬依赖修掉。
- **Gosec**：**197 条**发现横跨 16 条规则，全部落在存量代码上，且绝大多数是启发式误报
  （G101 匹配到的是错误码常量、G124 匹配到的是属性齐备的 Cookie、G202 匹配到的是字面量列名……）。

逐条修 197 处会改动 backup 切换 / 维护流 / 资产上传等业务语义；收窄扫描面则等于放弃这条门禁。
本仓选择第三条路：**用 `.gosec.json` 逐规则排除，并逐条写明理由**，同时把排除清单做成
**可核对、可收紧、不许悄悄变松**的仓内资产。

## 2. 基线口径（取数来源与时刻）

| 项 | 值 |
| --- | --- |
| 取数来源 | GitHub Actions `Security Scan` / `Gosec Security Scan`，run `48113782260`，job `147645581921` |
| 对应提交 | `f1a37437dc6db6b362642d8d57a6c22ade67dfd9`（main，即 v5.4.3） |
| gosec 版本 | **2.30.0**（action 锁 digest `ghcr.io/securego/gosec@sha256:7bcf1edd…`） |
| 取数时刻 | **2026-12-08T17:06:54Z**（CI 日志时间戳） |
| 发现总数 | **197** 条 / 16 条规则 |
| 机器可读基线 | `docs/security/gosec-baseline.json`（逐条 rule / file / line / severity / confidence） |

> ⚠️ 本地开发版 gosec（`Version: dev`）在同一提交上跑出 **196** 条，与 CI 差 **1** 条：
> `pkg/businesshost/http.go:81` 的 G118（CI 有、本地无）。
> ⇒ **基线以 CI 的 2.30.0 为准**（197 条）。

## 3. 排除清单（逐规则逐条理由）

| 规则 | 条数 | 范围 | 路径正则 | 分类 | 排除理由 | 证据 |
| --- | --- | --- | --- | --- | --- | --- |
| G101 | 3 | 全仓 | `.*` | 误报 | 命中的是认证**错误码常量**（`AUTH_INVALID_CREDENTIALS` 等），不是凭据字面量。G101 按「标识符含 credential 且值为字符串」的启发式匹配，error_type 常量被误判 | `biz/service/auth_errors.go:10,11,16` |
| G104 | 47 | 全仓 | `.*` | 存量债务 | 全部是 fire-and-forget 的记账 / 关闭调用（`markJobSucceeded`、`removePlan`、`markJournal`、`source.Close()`、`os.RemoveAll` 等）刻意不接返回值。逐条修会改动 backup 切换与维护流语义 | 分布见基线文件；集中于 `biz/backup/switch.go`(12)、`biz/maintenance/logical_stream.go`(5)、`biz/maintenance/compare_rows.go`(4)、`tests/e2e/.../remote/main.go`(5)。⚠️ 本仓 CI 无 errcheck / golangci-lint 覆盖，删掉本排除＝整类检查消失 |
| G115 | 77 | 全仓 | `.*` | 不可达 | 76 条是 `int` → `int32` 的 protobuf 响应字段赋值（计数 / 分页 / 长度，值域受请求体大小与 `MaxUploadSize` 等上限约束）；1 条是 argon2 摘要长度 `int` → `uint32`（恒为 32/64）。目标类型本身有界 | 74 条在 `biz/handler/**/*_service.go`；`biz/service/auth_password.go:123`（int→uint32）；`biz/service/environment_service.go:133`；`biz/service/pipeline_service.go:161` |
| G118 | 5 | 全仓 | `.*` | 刻意设计 | 后台 goroutine 故意用 `context.Background()` + 自带超时：backup 的恢复 / 预览 / 创建任务生命周期必须跨请求继续；host 的优雅停机必须脱离请求 ctx | `biz/backup/create.go:65`、`biz/backup/preview.go:138`、`biz/backup/restore.go:113`、`pkg/businesshost/host.go:156`、`pkg/businesshost/http.go:81` |
| G124 | 3 | 全仓 | `.*` | 误报 | Cookie 三属性齐备：`HttpOnly: true`、`SameSite: http.SameSiteLaxMode`、`Secure: settings.CookieSecure`。G124 只认 `Secure` 是**字面量** true，配置项变量被判缺失 | `biz/service/auth_session.go:202,215`、`biz/maintenanceweb/result_cookie.go:58` |
| G201 | 1 | 路径级 | `script/qa-dbtool/.*` | 本地工具 | 本地 QA 脚本用 `fmt.Sprintf` 拼表名；表名与列名来自命令行参数，且列名有白名单校验（`columns[column]`），不暴露在远程入口 | `script/qa-dbtool/main.go:91` |
| G202 | 1 | 全仓 | `.*` | 误报 | 拼接的是**字面量常量**列名切片 `authUserColumns`（包级 `[]string` 常量），不含任何外部输入 | `biz/backup/auth_preserve.go:13,46` |
| G204 | 1 | 全仓 | `.*` | 部署方自有 | 被执行的二进制路径来自部署方自有的 host 配置 `h.cfg.Binary`；参数是本进程刚写出的临时配置文件路径，不是请求数据 | `pkg/businesshost/host.go:137` |
| G301 | 8 | 全仓 | `.*` | 可接受 | 目录权限 0755：release / db / log 目录需同机运维可读。gosec 期望 ≤0750 | `biz/backup/paths.go:39`、`biz/service/archive_import.go:384`、`biz/service/release_service.go:258`、`biz/service/release_storage.go:51,135`、`biz/service/service.go:329`、`pkg/database/database.go:94`、`pkg/logging/logging.go:19` |
| G302 | 4 | 全仓 | `.*` | 可接受 | 文件权限 0644：导出产物与前端静态资源需可读。gosec 期望 ≤0600 | `biz/service/archive_import.go:387`、`biz/service/asset_service.go:173`、`biz/service/release_storage.go:138`、`pkg/businesshost/http.go:77` |
| G304 | 30 | 全仓 | `.*` | 误报为主 | 路径由变量拼接。backup 侧的路径条目统一经 `safeRelativePath` 校验（5 处调用点），release 侧写入目标统一经 `ensureWithinRoot` 校验，asset 侧自 v5.4.5 起写入前统一经 `assetDiskPath` 做根目录包含校验（文件名另经 `normalizeAssetFileName` 归一化），其余是仓内固定子目录 / 部署方自有目录拼接。**曾覆盖的 2 处真实缺陷已在 v5.4.5 修掉，见 §5** | 误报 28 处：backup 侧 14（`biz/backup/**`）、`biz/service/release_snapshot_store.go:69`、`biz/service/release_storage.go:122,138,184`、`pkg/config/config.go:190`（部署方给的 `--config` 路径）等；**已修 2 处**：`biz/service/asset_service.go`（写入侧文件名归一化 + 落盘根目录包含校验）与 `biz/service/resource_files.go`（读取侧根目录包含校验）—— 见 §5 与 v5.4.5 |
| G401 | 1 | 全仓 | `.*` | 死代码 | `GetMD5Hash` 用 md5 做非安全摘要；**全仓零调用**（只有定义，没有任何引用点） | `pkg/common/common.go:72`（定义在 `:71`） |
| G501 | 1 | 全仓 | `.*` | 死代码 | 同上：`crypto/md5` 的 import 被 G501 拦，唯一用处就是上面那个零调用函数 | `pkg/common/common.go:5` |
| G701 | 2 | 路径级 | `script/qa-dbtool/.*` | 本地工具 | 本地 QA 脚本直连 SQLite，查询串由命令行参数拼装（列名走白名单校验），不暴露在远程入口 | `script/qa-dbtool/main.go:112,126` |
| G703 | 12 | 路径级 | `tests/e2e/.*`；`script/qa-dbtool/.*`；`biz/service/release_storage\.go` | 测试 / 工具 / 部署方自有 | 9 条在 e2e 固件（自造临时目录与文件）；1 条在本地 QA 工具；2 条是 release storage 根目录 —— 根目录来自部署方 `RAINBOW_RELEASE_DIR` 环境变量（代码已校验必须为绝对路径）或进程工作目录下的默认相对目录 | `tests/e2e/remote-api/backend-fixes/remote/main.go:147,159,175,216,223,230,240,243,244`；`script/qa-dbtool/main.go:183`；`biz/service/release_storage.go:51,55` |
| G706 | 1 | 全仓 | `.*` | 可接受 | 启动期一次性日志，打印部署方自有的 `BASE_PATH` 环境变量值；不在请求上下文，无回显面 | `main.go:50` |

合计 **197** 条 / 16 条规则。

## 4. 分类口径

| 分类 | 含义 | 处置取向 |
| --- | --- | --- |
| 误报 | gosec 的启发式在该处不成立，风险实际不存在 | 永久排除，但每次 gosec 升级要复核 |
| 不可达 | 风险存在但触发前提在本仓不可达（值域 / 生命周期约束） | 可长期排除，约束一旦消失必须收回 |
| 部署方自有 | 输入来自部署方自己的配置 / 环境变量 / 命令行，不是外部请求 | 永久排除 |
| 本地工具 / 测试 | 只在 e2e 固件或本地 QA 脚本里，不在生产路径 | 路径级排除，保留仓内其它路径的覆盖 |
| 可接受 | 权限 / 日志等属有意为之且风险可接受 | 可长期排除，收紧前先对齐部署文档 |
| 存量债务 | 真实存在但本轮不改（改了就动业务语义） | 必须给出收紧路径，见 §6 |

## 5. 已修：G304 曾覆盖的真实路径穿越（v5.4.5）

排除不等于没病。**G304 的仓级排除曾覆盖下面 2 处真实缺陷**，v5.4.5 已修（issue #73）：

- **写入侧** `biz/service/asset_service.go`：`relativePath := filepath.Join(uploadDirectory, fileID, fileName)`，
  其中 `fileName` 直接取自 multipart 的 `fileHeader.Filename`（`biz/handler/asset/asset_service.go:183`），
  **没有做 `filepath.Base` 归一化**。`filepath.Join` 会把 `..` 折叠掉 ⇒ 文件名可越出 `data/uploads/<fileID>/`；
  落盘用 `os.OpenFile(..., O_CREATE|O_EXCL, 0644)`（已存在会失败，但新路径仍可创建）。
- **读取侧** `biz/service/asset_service.go`（`GetAssetFile`）与 `biz/service/resource_files.go`：
  用 `filepath.Join(dataDirectory, asset.Path)` 读回，而 `asset.Path` 就是上面那条相对路径。
- **对比**：backup 侧有统一校验 `safeRelativePath`（`biz/backup/paths.go:199`，5 处调用点），asset 侧此前**没有**。
- **触发前提**：已认证且具备资源上传权限的调用方（multipart `filename` 可控）。

### v5.4.5 的修法

1. **写入侧归一化**：新增 `biz/service/asset_path_safety.go` 的 `normalizeAssetFileName`——
   反斜杠按分隔符处理（Windows 客户端会带全路径）后只取最后一段；归一化后为空 / `.` / `..` /
   含 NUL / 超长 ⇒ 拒绝。归一化后的名字同时落库，保证「库里看到的」与「磁盘上的」是同一个名字。
   `writeAssetPayload` 是所有写入路径的唯一收口点（`UploadAsset` 与跨范围迁移都经它）。
2. **读侧根目录包含校验**：新增 `assetDiskPath`——把库里的相对路径解析为 `data` 目录内的落盘路径，
   越界即拒绝；读取侧（`GetAssetFile` / `readManagedAssetFileBytes` / 冻结校验 / release 取源）全部改走它。
   库里的 `asset.Path` 可能来自旧数据或导入数据 ⇒ 不假设它安全。
3. **表驱动测试**（`biz/service/asset_path_safety_test.go`）：文件名取 `../../evil.txt`、`..\evil.txt`、
   空名、含分隔符、超长名；端到端用例断言落盘位置与「data 目录之外没有文件」。
   判据做过变异自证：还原成修复前行为（不归一化 + 无包含校验）后用例判红（逃逸落点 `data/evil.txt`、`../evil.txt`）。

⚠️ **排除清单本身还没收紧**：G304 仍是仓级排除（`.*`），见 §6。代码修好不等于门禁变严——
真正变严要等 G304 拆成路径级排除（需按 CI 的 gosec 2.30.0 重新取数）。

## 6. 如何收紧（每条排除的退出条件）

| 规则 | 收紧动作 |
| --- | --- |
| G104 | 补 `errcheck`（golangci-lint）进 CI，把「未处理错误」变成独立检查；再逐条把 fire-and-forget 改成显式 `_ =` 标注或上抛 |
| G115 | 若 protobuf 响应字段改 int64，可整条收回 |
| G118 | 设计使然，保持排除 |
| G301 / G302 | 若目录 / 文件权限收到 0750 / 0600 并同步部署文档，可整条收回 |
| G401 / G501 | 删掉零调用的 `GetMD5Hash` ⇒ 两条排除同时收回 |
| G304 | 代码侧已修（v5.4.5：文件名归一化 + 根目录包含校验）；下一轮把 G304 从「全仓」拆成路径级排除，逐条收窄——收窄必须按 CI 的 gosec 2.30.0 重新取数，并把 asset 侧的落盘点（`biz/service/asset_path_safety.go` 及其调用方）一并纳入路径级排除 |
| G101 / G124 / G202 / G204 / G706 | 启发式误报，长期排除；**gosec 升级时必须复核**（基线 diff 会把新版本多出来的发现暴露出来） |

## 7. 门禁自检：配置 ↔ 文档 ↔ 基线三方一致

CI 的 Gosec 作业在 gosec 步骤之后跑 `script/check-gosec-exclusions.py --self-test`，检查：

1. `.gosec.json` 结构合法（`path` 可编译成正则；`rules` 为 `G\d{3}`）。
2. 基线结构合法（`total` 与实际条数一致；per-rule 计数一致）。
3. **覆盖完整**：基线里每一条发现都必须被某条排除覆盖 ⇒ 删掉任一排除即判红。
4. **无空排除**：每条排除至少覆盖基线里一条发现 ⇒ 加一条不生效的排除即判红。
5. **规则集三方一致**：配置 / 文档 / 基线的规则集合完全相同。
6. **路径逐条一致**：文档「路径正则」列 == 配置里该规则的全部 `path`。
7. **范围一致**：文档标「全仓」的规则，配置路径必须恰为 `.*`；标「路径级」的反之。
8. **条数一致**：文档「条数」列 == 基线该规则的条数。
9. **文档不可掏空**：分类 / 排除理由 / 证据三列不得为空。

脚本自带 `--self-test`：对配置 / 文档 / 基线各注入一种变异（删排除、加空排除、改条数、改路径正则、
删文档行、清空某规则基线、写非法正则、掏空理由），断言**每一种都被判红** ⇒
判据的「牙齿」在 CI 里自证，不靠人相信。

### 这套自检能管住什么、管不住什么

- **管得住**：排除清单与文档 / 基线不一致、少排除、多排除、文档被掏空 —— 全部判红。
- **管不住**：把配置与文档**一起**放宽（例如把路径级改成全仓）—— 自检只会发现二者一致，
  不会判定「这个放宽对不对」。**这类改动只能靠评审**，所以 §8 的纪律是硬要求。
- **另有牙齿**：CI 里 gosec 带 `-conf` 真跑 ⇒ 配置一旦漏排除（收紧）或漏改（新发现），
  gosec 自己就会报出来，作业直接红。

## 8. 变更纪律

- 改 `.gosec.json` ⇒ **必须同 PR** 改本文档的表格（路径正则 / 条数 / 理由）与（必要时）`gosec-baseline.json`。
- 新增 / 删除一条排除 ⇒ PR 里写清「为什么这条现在可以排除」，并同步 §6 的退出条件。
- gosec 升级（改 action digest）⇒ 基线与新版本不一致 ⇒ 重新取数（本地 `gosec -fmt=json` 或 CI 日志），
  更新基线 + 表格 + 配置，并**逐条复核新版本多出来的发现**。
- 基线是「取数时刻的快照」：源代码改掉一条发现后基线会变旧，这是**故意**的 ——
  基线不应因为代码变好而失败；但新发现由 CI 的 gosec 步骤自己抓。
