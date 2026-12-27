# PhotosSmart v1.1.3 (Gemini) 交接记录与上下文记忆

适用于 Gemini、Codex 及其他维护者。独立安装技能时，从 https://github.com/FangIiding/PhotosSmart 获取源码。当前开发分支为 `gemini/v1.1.0-dual-nic`（基于 `v1.0.0-gemini` / `a39f5e5` 演进；主分支 `main` 停在 `ccf9276` / `v0.12.0`）。开发产物 EXE 保持 `_gemini` 后缀命名。

## 1. 里程碑演进历史

| 版本 / 提交 | 核心交付 |
| --- | --- |
| `v0.11.1` / `58f280a` | 基于 gotohp 的 Windows 便携单 EXE、中文界面、IPv4 调度、16 MiB 分片与 DPAPI 本地存储 |
| `v0.12.0` / `067894f` | 普通媒体串行批量提交（最多 50 项）、SQLite 任务快照与增量相册日志、Windows 版本资源 |
| `v0.12.1` / `96d4e33` | 按账号共享 RPC 预算（`core/rpc_budget.go`）、429 `Retry-After` 共享冷却、脱敏且 4 秒自动消失的红色聚合告警弹窗 |
| `v0.12.2` / `6b6c11e` | 已有云端相册 ID 的旧 `confirmed=0` 记录重启自动解锁、`AddMediaToAlbum` 安全重试、实时相册写入进度、RPC 预留调至 10% |
| `v0.13.0` / `754304d` | 流式批量查重（`core/batch_hash.go`，实测 FormatA 最高 1,000 哈希/RPC）、409 合并为单次批量核对 |
| `v0.13.1` / `37a4e2f` | 5 档自适应多路批量查重（`5×5 / 4×25 / 3×125 / 2×250 / 1×500`）、非阻塞相册队列 + 500 项/批 + 3 相册并发、`BearerToken()` 并发锁 |
| `v0.13.2` / `adee812` | **紧急回退**：恢复 `photosdata-pa.googleapis.com` 走已验证的 `rules.json` 入口（`47.102.115.14`），修复 Google 上传边缘 IP 鉴权返回 `HTTP 403 AccessDenied` |
| `v1.0.0` / `a39f5e5` | 里程碑大版本（本地标签 `v1.0.0-gemini`），三大元数据接口全批量化与 `audit.py` 0 告警通过 |
| `v1.1.0` / `f5eb5d9` | 多网卡双流并发加速（`core/nic_windows.go`），支持有线 + 手机热点/USB 共享等任意 2+ 张物理 IPv4 网卡叠加及单网卡速率/流量统计 |
| `v1.1.1` / `06b32b8` | 基于实时总带宽与会话峰值的 16 MiB 分片无损换线（`shouldSwitchSlowChunk`）；正文池默认禁用低速中转 `47.102.115.14` |
| `v1.1.2` / `53e0117` | 逐项解析 `CreateMediaItemsResponse` 状态码与 `UploadToken` 回显，隔离坏文件不连坐、过期 `pending` 凭据自动清理重传、同次运行内 SHA-1 内存去重 |
| `v1.1.3` / `71364e4` | 滑动窗口重构为快启动（`max(8, 上限/2)` 起步）+ 慢降速（丢包只砍 1 个通道，429 温和降 25%） |

## 2. 核心架构与已验证协议记忆

### 2.1 控制面与数据面严格分离（红线教训）
- **控制面 (`photosdata-pa.googleapis.com`)**：查重（`5084965799730810217`）、提交（`16538846908252377752`）、建相册（`8386163679468898444`）、加相册（`484917746253879292`）**必须继续走 `rules.json` 映射的已验证入口（当前为 `47.102.115.14`）**，且走系统默认路由。
  - **踩坑教训（v0.13.1）**：Google 正文边缘 IP（如 `34.144.170.27`、`142.250.197.123`）对 `photosdata-pa` 无凭据探测返回 `HTTP 401`（具有误导性），但带真实 Bearer Token 请求会直接返回 **`HTTP 403 <Code>AccessDenied</Code>`**！
  - **铁律**：更改任何服务端入口 IP 前，必须使用真实授权验证拿到 `HTTP 200`，禁止仅凭未鉴权 `401` 做切换决策。
- **数据面 (`photos.googleapis.com`)**：16 MiB 正文分片 PUT 走 16 个优选 Google 边缘 IP 池 + 可选多网卡绑定。
  - `47.102.115.14` 在 256 KiB 探测中延迟低，但长连接正文吞吐仅约 `200 KB/s`，已在 `poolIPs` 末尾默认禁用（保留给 `rules.json` 控制面）。

### 2.2 按账号共享 RPC 配额（`core/rpc_budget.go`）
- 统一纳管所有 `photosdata-pa.googleapis.com` 请求，不计入正文分片 PUT、认证和线路探测。
- 默认 `400 次/分`（界面 `60–480` 可调），预留 `10%` 给提交与相册避免查重饿死提交；命中 `HTTP 429` 优先遵守 `Retry-After`，进入账号级共享冷却并在界面展示滚动用量、P50/P95 延迟与倒计时。
- 界面所有红色错误弹窗在 `frontend/src/App.vue` + `frontend/src/utils/errorFormat.ts` 按错误类别聚合计数、脱敏隐藏原始二进制/账号/项目标识，并固定在 **4 秒内自动消失**（`3.5s` duration + `3.8s` 兜底 `dismiss`）。

### 2.3 三大元数据接口批量化与真实 Protobuf 协议细节
1. **批量云端查重 (`core/batch_hash.go`)**：
   - 实测 `HashCheck`（`5084965799730810217`）采用 FormatA（`field1 { repeated field1 { sha1Hash = 1 }; field2 {} }`），单次最高实测支持 **1,000 个哈希（约 521 ms）** 且精确返回 `(sha1 -> media_key)`。
   - 线上采用 8 路本地 SHA-1 + 5 档自适应并发：`5×5`（积压 <20）、`4×25`（≥20）、`3×125`（≥100）、`2×250`（≥200）、`1×500`（≥400）。命中远端重复直接跳过上传线程池并保留 `MediaKey` 送入相册队列。
   - `pipeline.uploadedKeys` 额外做同次运行内 SHA-1 内存去重，避免同目录多份相同文件重复上传撞批。
2. **批量提交与逐项状态码解析 (`core/batch_commit.go`)**：
   - 普通媒体按每批最多 `50` 项、从首项开始聚合最多 `1.2s`，串行提交。
   - **实测抓包确认的 `CreateMediaItemsResponse.Item`（顶层 repeated `field 1`）完整结构**：
     - `field 1 (bytes)`：逐字节原样回显请求里的 `MediaItemBlueprint.upload_token`（可抗乱序、抗截断精准定位）；
     - `field 2 (varint)`：Google 标准逐项状态码：
       - `0` = `OK`（伴随 `field 3` 里的 `MediaKey`；文件已存在云端时也会返回 `0` 与原 `MediaKey`）
       - `3` = `INVALID_ARGUMENT`（单文件损坏或格式/编码不被支持，伴随 `field 4` 子原因码；**绝不折半全局窗口**，仅对该文件报错）
       - `5` = `NOT_FOUND`（Scotty 上传凭据已过期或无效，例如旧 `tasks.db` 残留的 `pending`；触发 `pipeline.executePrepared` 清理该 `pending` 记录并自动重新上传 1 次，由 `fileJob.handedOff` 保护 `dispatchStream` 状态计数不漂移）
       - `6` = `ALREADY_EXISTS`（同批重复或并发冲突，查重恢复或拆批重试）
       - `4 / 8 / 10 / 13 / 14` = 服务端临时波动（查重 + 拆批重试）
     - `field 3 (bytes)`：`ResultItem { field 1 = media_key }`。
   - 已成功返回有效 `MediaKey` 的同批文件立即放行，绝不再因单个异常项整批报“响应不完整”或触发并发窗口折半。
3. **非阻塞多相册同步 (`core/album_journal.go`)**：
   - 使用无界 FIFO `albumQueue` 解耦上传与相册，单批上限 `500` 项，支持最多 **3 个不同相册并发写入**（同一相册内部严格串行）。
   - 本地 `Data/Resume/tasks.db` 表结构：`snapshot`、`pending`、`albums`、`members`。
   - **相册映射规则（排查用户问题必知）**：
     - 自动创建相册：`auto:<目录绝对路径小写>`；
     - 上传到指定相册：`manual:<相册名称>`；
     - 显式填 `AF1Qip...` 标识：直接追加到对应云端相册，不受本地缓存限制。
     - **注意**：用户在 Google 相册网页手动删除云端相册不会删除图库照片；但若本地 `tasks.db` 仍存着同 `identity` 的 `albums` 和 `members (confirmed=1)`，再次拖入同路径/同名时会跳过已记录项，新增项会拿已删旧相册 ID 请求导致 `404`。绕开方法：改用「指定相册」填临时新名再改回原名，或在无其他未完成相册任务时删除 `Data/Resume/tasks.db`（保留 `Data/Accounts`）。

### 2.4 双网卡双流加速、分片换线与滑动窗口
- **多网卡双流 (`core/nic_windows.go`, `core/performance.go`, `core/direct.go`)**：
  - 自动枚举已联网 IPv4 物理/手机热点网卡，过滤常见虚拟/TUN 网卡；Windows 底层拨号通过 `LocalAddr` + `ws2_32.dll` `setsockopt(IPPROTO_IP, IP_UNICAST_IF, ntohl(ifIndex))` 将不同上传连接精准分流到各勾选网卡。
  - 按 `(NIC, IP)` 独立统计实时速度、累计字节与故障冷宫隔离；某张网卡断开时自动跨网卡断点续传。
  - **已实测验证**：有线上传、热点上传、以及单文件第 1 片走有线 + 第 2 片切热点，三者混合经默认元数据路由批量提交均返回 `HTTP 200` 且 `3/3` 入库查重命中。
- **带宽感知 16 MiB 分片无损换线 (`core/smart_upload.go`, `core/performance.go`)**：
  - 仅在 16 MiB 完整分片边界评估，不浪费已传字节、不误隔离正常 IP、每文件最多切 3 次、开启全局限速（`Limit > 0`）时禁用。
  - 高并发（活跃 ≥ 3 路）：单分片均速 `< 0.4 × (实时总速度 / 活跃路数)` 才判定为拖后腿慢线；
  - 低并发尾文件（活跃 1～2 路）：对照当前会话实测峰值带宽判定空载慢线，解决最后剩一个大视频粘死在低速线路的问题。
- **快启动 + 慢降速滑动窗口 (`core/pipeline.go`)**：
  - 初始窗口 `max(8, 上限/2)`（4→4，8→8，16→8，32→16），首次遇错前快启动每完成 1 项 `+2`（接近上限 `+1`，间隔 250ms），32 路约 12 个文件即可拉满；
  - 普通网络丢包/断流/超时/409 **只砍 1 个通道**（`limit - 1`，冷却 2s），平滑恢复（每完成 `max(2, limit/4)` 项 `+1`）；
  - 账号级 `HTTP 429` 温和回退 25%（`limit - max(1, limit/4)`，冷却 4s）。

## 3. 未实现的待办需求（按优先级）

1. **P0 小修复：相册写入超时漏重试 (`core/album.go`)**
   - 现象：曾出现 `相册「xxx」已暂停：Post "https://photosdata-pa.googleapis.com/.../484917746253879292": context deadline exceeded`。
   - 根因：`isRetryableAlbumError`（`core/album.go:168-183`）只匹配字符串 `"timeout"` / `"connection"`，漏判 Go 标准 `context.DeadlineExceeded` 和 `net.Error`，导致 `AddMediaToAlbum` 一遇 25 秒拨号/TLS 抖动超时**零重试直接永久暂停相册**。
   - 修复方向：在 `isRetryableAlbumError` 中补充 `errors.Is(err, context.DeadlineExceeded)`、`net.Error`、`io.EOF` / `unexpected EOF`；同时在 `album_journal.go` 报错文案脱敏原始 URL；可选增强：遇到 `HTTP 404`（云端相册已被用户手动删除）时给出更明确指引或提供安全清理旧相册映射的能力。
2. **中大型需求：云端占额度照片检测 → 原图下载校验 → 删云端 → 免配额重传**
   - 目标：找出云端实际占用存储额度的照片/视频，无损下载并校验字节/SHA-1 一致后，由用户确认彻底删除（清空回收站避免 SHA-1 去重命中旧计费项），再免配额重传并加回原相册（保持原相册名与原时间戳，无 EXIF 图片通过回写 `FileLastModifiedTimestamp` 保住时间线位置）。
   - **第一步前提**：必须先在获授权测试账号上做纯只读原型探测，验证移动端 `SyncUserMedia` 接口字段（配额占用字节、原文件大小、SHA-1、原图下载地址、`utc_timestamp`、所属相册列表）以及下载原图字节与本地 SHA-1 100% 一致。
   - **安全红线**：严格分阶段（只读扫描 → 下载校验 → 用户显式确认删除 → 免配额重传与相册还原），禁止无人值守“边下边永久删”。注意说明局限：旧分享链接、星标、在线编辑记录会重置；手动拖拽排过序的相册如需原位插回需额外研究重排 RPC。
3. **中大型需求：A 账号图库迁移到 B 账号**
   - 与上项共用 `SyncUserMedia` + 原图下载底层能力，支持边下边传流式中转并重建相册（当前已有零流量替代方案为官方 Partner Sharing，或 Takeout 导出后用 PhotosSmart 重传）。

## 4. 常用验证与构建命令

本地工具链已在系统 PATH（PowerShell 新会话如未生效先刷新 Machine/User PATH）；`./build.ps1` 若受 ExecutionPolicy 拦截可直接执行内联命令：

```powershell
$env:Path = [Environment]::GetEnvironmentVariable('Path','Machine') + ';' + [Environment]::GetEnvironmentVariable('Path','User')
go vet -tags cli ./core
go test -tags cli -count=1 ./...
Set-Location frontend; pnpm.cmd run build; Set-Location ..
go run ./internal/versionres
go build -tags production -ldflags="-s -w -H windowsgui -X main.Version=1.1.3" -o bin/PhotosSmart-v1.1.3-win-x64_gemini.exe .
python ./skills/photos-smart/scripts/audit.py
```

测试说明：离线单测均使用模拟 HTTP / 合成媒体，禁止在仓库中写入真实账号邮箱、本地用户路径、局域网 IP、Token 或测试媒体。需要实测 Google 接口时，仅在用户授权的测试账号下使用 `2000-01-01` 合成微型图并列出文件名便于清理。
