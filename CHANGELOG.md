# rainbow_bridge CHANGELOG

## [v5.4.5] — 2026-12-12

### 修复

- **security** · 资源上传的文件名未归一化 ⇒ 路径穿越（CWE-22）已修复（#73）。
  写入侧此前把 multipart 的 `filename` 直接拼进落盘路径，`filepath.Join` 会把 `..` 折叠掉
  ⇒ 文件名可越出 `data/uploads/<fileID>/`；读取侧用 `filepath.Join(dataDirectory, asset.Path)`
  读回，同样可越界。触发前提：已认证、且具备资源上传权限的调用方（multipart `filename` 可控）。
  - 写入侧：新增 `biz/service/asset_path_safety.go` 的 `normalizeAssetFileName`——
    反斜杠按分隔符处理（Windows 客户端会带全路径）后只取最后一段；
    归一化后为空 / `.` / `..` / 含 NUL / 超长（>255 字节）一律拒绝；归一化后的名字同时落库。
    `writeAssetPayload` 是所有写入路径的唯一收口点（`UploadAsset` 与跨范围迁移都经它）。
  - 读取侧：新增 `assetDiskPath`——把库里的相对路径解析为 `data` 目录内的落盘路径，越界即拒绝；
    `GetAssetFile` / `readManagedAssetFileBytes` / 冻结校验 / release 取源全部改走它
    （库里的 `asset.Path` 可能来自旧数据或导入数据 ⇒ 不假设它安全）。
  - 表驱动测试 + 端到端用例：文件名取 `../../evil.txt`、`..\evil.txt`、空名、含分隔符、超长名；
    端到端断言落盘位置与「data 目录之外没有文件」。判据做过变异自证：还原成修复前行为后判红
    （逃逸落点 `data/evil.txt`、`../evil.txt`）。
- **docs** · `docs/security/gosec-exclusions.md` §5 由「已知待修」改为「已修（v5.4.5）」并写明修法；
  §3 的 G304 行改注「2 处已修」；§6 写明「代码侧已修、排除清单收紧待下一轮按 CI 的 gosec 2.30.0 重新取数」（#73）。
## [v5.4.4] — 2026-12-12

### 修复

- **ci** · 主干 `Security Scan` 的 Gosec 作业改为带配置运行（`args: -conf .gosec.json ./...`）。
  排除规则集中在仓根 `.gosec.json`：16 条规则、18 条排除项 —— G703 / G701 / G201 走**路径级**收窄
  （`tests/e2e/.*`、`script/qa-dbtool/.*`、`biz/service/release_storage\.go`），
  其余 13 条为**仓级**排除。逐条理由写在 `docs/security/gosec-exclusions.md`，
  取数基线（gosec 2.30.0，CI run 48113782260，main@f1a3743，2026-12-08T17:06:54Z，197 条 / 16 规则）
  见 `docs/security/gosec-baseline.json`（#60）。

### 新增

- **ci** · `script/check-gosec-exclusions.py`：核对「`.gosec.json` ↔ 排除清单文档 ↔ 基线」三方一致
  （覆盖完整、无空排除、规则集一致、路径逐条一致、范围一致、条数一致、文档不可掏空），
  并自带变异自证（8 种变异必须全部被判红）。该脚本在 Gosec 作业里运行 ⇒
  排除清单不能悄悄变松、变空或与文档脱节（#60）。

### 杂项

- **deps** · `github.com/klauspost/compress` 抬到 **v1.20.2**（Trivy 新公告 CVE-2026-116591：
  crafted zstd 压缩输入可致 DoS，修复版本 v1.20.2；此前装的 v1.19.2）。
  主干 `Security Scan` 的 Trivy 面因此转红，本版本一并抬到修复版本（#60）。
- **security** · 核对 Gosec 排除清单时发现资源上传的文件名未做 `filepath.Base` 归一化，存在路径穿越
  （写入侧 `biz/service/asset_service.go:217`，读取侧 `biz/service/asset_service.go:293`、
  `biz/service/resource_files.go:112`）。本版本**未修复**，已立单跟踪（#73）；
  如实标注与修法见 `docs/security/gosec-exclusions.md` §5 —— 该处的 G304 已被仓级排除覆盖、
  门禁会静音它，修完才能把 G304 拆回路径级排除（#60）。

## [v5.4.3] — 2026-12-09

### 修复

- **backup** · zip 大小防护不再被负 limit 静默关闭：`biz/backup/validate.go` 里
  `entry.UncompressedSize64 > uint64(limits.MaxExtractedBytes)` 的比较，limits 为 int64，
  负值转 uint64 会回绕成约 1.8e19 ⇒ 这条「太大就拒」的判断恒为假。
  修复后先排除负值再比较，entry 与 manifest 两处大小防护均生效（#60）。
- **backup** · 磁盘可用空间计算在 Linux 上不再把负的 block size 回绕成巨大值：
  `syscall.Statfs_t.Bsize` 在 Linux 是 int64（Darwin 是 uint32），
  `uint64(stat.Bsize)` 在 Bsize 为负时回绕 ⇒ 可用空间被算成 MaxInt64（"空间无限"），
  空间检查形同虚设。修复后 block size 统一走 int64 并钳负值为 0，
  乘法在 uint64 空间完成并饱和到 MaxInt64（#60）。

### 新增

- **runtime** · `runtime/overview` 暴露 pipeline / environment 的 `sort_order`。

### 杂项

- **deps** · `vue/` 依赖链抬到 Trivy 修复版本（nanoid / postcss / source-map-js /
  @vue/server-renderer），主干 `Security Scan` 的 Trivy 面不再因 9 条 HIGH 长期红（#60）。
- **deps** · Go 依赖批量抬升（minio-go / protobuf / gorm-postgres / x-crypto / go-sqlite）。
- **deps-docs** · 修复文档依赖锁步错位，@vuepress 家族对齐 rc.32 / rc.138。
- **ci** · actions/setup-go、actions/setup-node 升到 v7。
- **release** · 本版本一并收录此前已写入 CHANGELOG 但未打 tag 的 v5.4.1 段
  （恢复公开的 `GET /api/v1/runtime/config` 与 `GET /api/v1/runtime/static`，
  渠道更新恢复 v5.3.0 的表单 / Protobuf / JSON 兼容行为）。

## [v5.4.2] — 2026-11-24

- `GET /api/v1/runtime/config` 新增可选 `version` 和 `content_format`。省略 `version` 读取当前生效快照，指定 `version` 读取同一环境和渠道的固定版本。
- 省略 `content_format` 时保留 Insights 现有响应格式。新调用方可显式传 `json` 读取网页链接对象，或传 `raw` 读取字符串。EWork 使用的 `/runtime/release` 和两个 ZIP 下载入口继续接受现有请求。

## [v5.4.1] — 2026-11-20

- 恢复公开的 `GET /api/v1/runtime/config` 和 `GET /api/v1/runtime/static`，兼容已有 Insights 客户端和品牌资源打包。两条入口沿用 `v5.2.0` 的调用方式，读取当前生效快照。`GET /api/v1/runtime/release` 和 `GET /api/v1/runtime/release/static` 继续用于版本读取和固定导出。
- 渠道更新恢复 `v5.3.0` 的表单、Protobuf 和 JSON 兼容行为。旧请求体中的 `sort_order: 0` 保留已有排序。虹桥管理台通过 `set_sort_order` 查询参数提交明确的排序值。

## [v5.3.0] — 2026-11-13

### **BREAKING**：对外旧 runtime HTTP 入口退役

旧配置入口 `GET /api/v1/runtime/config` 与旧静态包入口 `GET /api/v1/runtime/static`
（含路由注册、handler、IDL service 项、公开访问白名单条目）全部删除。
**旧客户端必须改用现行入口**：

- 读配置 → `GET /api/v1/runtime/release`（`x-environment`/`x-pipeline` 头，可选 `version`、`scope_id`、`content_format`）
- 下载静态包 → `GET /api/v1/runtime/release/static`（同头，可选 `version`、`scope_id`、`expected_snapshot_id`）

行为差异：旧入口对非 UUID `scope_id` 返回 400 `SCOPE_INVALID_REQUEST`；
现行入口与 `runtime/release` 口径一致，未知/非法 `scope_id` 返回 404 `SCOPE_NOT_FOUND`。

### 其他清理

- 删除仅测试使用的 `Service.ExportActiveReleasePackage`（空 pin 兼容转发），测试改用 `ExportActiveReleasePackageWithScope`
- 删除 `Logic.GetConfigByKey`（无 scope 的 legacy 查询死代码）及仅为它保留的 `ConfigDAO.GetByResourceKeyOnly`
- 删除 `RuntimeReleaseLegacy`/`normalizeLegacyScopeID` legacy 适配层；`ExportActiveReleasePackageWithScope` 的 scope pin 校验与 `runtime/release` 统一
- 管理台前端删除零调用的 `runtimeApi.config`/`runtimeApi.exportStatic` 旧客户端方法及配套死类型
- 维护切换验收、e2e/性能/探针/Postman 资产同步迁移到现行入口
