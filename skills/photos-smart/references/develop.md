# 开发手册

## 按任务选环境

在技能目录运行下列检查。脚本仅调用版本命令和读取常见注册表项，不负责安装。输出包含本机路径，对外分享时删去个人路径。

~~~powershell
./scripts/check-env.ps1 -Mode Run
./scripts/check-env.ps1 -Mode Test
./scripts/check-env.ps1 -Mode Build
~~~

- Run 查 Windows 及 WebView2，无需编译器。下载和检查脚本使用 PowerShell；直接双击 EXE 无需运行脚本。
- Test 查 Go。仅执行后端测试可用 `go test -count=1 -tags cli ./...`。本项目以 Windows 为目标。CLI 构建标签不覆盖生产 GUI。
- Build 查 Go、Node 和 pnpm。`go.mod` 声明 Go 1.27.4+，`frontend/.node-version` 推荐 Node.js 24+，搭配 pnpm 11。脚本输出表示是否匹配参考版本，不匹配时核实兼容性。
- Audit 只查 Python 3 和 Git，All 汇总各项。读取指南或执行客户端无需这两项。Git 用于版本管理，GitHub CLI 只是一种发布方式。

当前终端找不到命令时，先刷新环境变量再核对：

~~~powershell
$env:Path = [Environment]::GetEnvironmentVariable('Path','Machine') + ';' + [Environment]::GetEnvironmentVariable('Path','User')
Get-Command go.exe,node.exe,pnpm.cmd -All
~~~

跨编辑器开发时优先使用独立安装的工具和用户 PATH，修改后重启相应编辑器。不要将某个 AI 宿主的内部缓存目录作为通用依赖。

## 依赖与构建顺序

在仓库根目录执行 `./build.ps1`（如受 PowerShell ExecutionPolicy 限制，按下方步骤直接执行）。首次构建需要访问 Go 和 npm 依赖源，或已有完整缓存，不需要 Google 账号。

1. `frontend` 下 `pnpm.cmd install --frozen-lockfile --ignore-scripts` 按 `pnpm-lock.yaml` 安装。失败先核对版本和网络，不默认删除锁文件。`pnpm.cmd run build` 先 `vue-tsc` 再 Vite，生成 `frontend/dist`。前端使用 Vue 3、TypeScript、Tailwind CSS、Reka UI、Wails runtime。
2. `go vet -tags cli ./core` 与 `go test -tags cli -count=1 ./...`。Go 依赖由 `go.mod` 和 `go.sum` 管理，包括 Wails v3、Koanf、Protobuf、SQLite、Tink、Cobra 与终端界面组件。正常构建不需要另装数据库服务、Wails CLI 或 `protoc`。生成代码在 `generated/`，修改协议时另行核对生成方式。
3. 运行 `go run ./internal/versionres` 生成 Windows 版本资源，再执行 `go build -tags production`（含 `-ldflags="-s -w -H windowsgui -X main.Version=..."`）。`main.go` 嵌入 `frontend/dist` 和 `rules.json`。分支开发产物命名带 `_gemini` 后缀（如 `bin/PhotosSmart-v1.1.3-win-x64_gemini.exe`）。
4. GUI 冒烟验证使用单独目录，检查首次启动、退出、再启动和 `Data` 目录位置。单元测试不涵盖真实登录和云端入库。

## 代码地图和回归测试

| 修改目标 | 入口和关键约束 | 关键测试 / 检查 |
| --- | --- | --- |
| 桌面启动、拖放、告警和界面 | `main.go`、`frontend/src/App.vue`、`Upload.vue`、`SettingsPanel.vue`、`frontend/src/utils/errorFormat.ts`；红窗 4 秒自动消失并脱敏 | `pnpm.cmd run build`、新目录启动与拖放验证 |
| 账号和便携存储 | `core/configmanager.go`、`googleauth.go`、`portable.go`、`portable_windows.go`；保留 DPAPI、目录锁和错误脱敏 | `TestPortableWindows`、`TestGoogleAuthenticationRejectsRedirects` |
| RPC 配额与 429 冷却 | `core/rpc_budget.go`、`core/api.go`；只计入 `photosdata-pa` 元数据 RPC，遵守 `Retry-After` | `go test -tags cli -count=1 ./core -run TestRPCBudget` |
| 批量查重与批量提交 | `core/batch_hash.go`、`core/batch_commit.go`、`core/pipeline.go`、`core/upload.go`；逐项解析状态码与 `UploadToken` 回显、过期 `pending` 自愈、快启动/`-1` 滑动窗口 | `TestBatchCommitPayload`、`TestSendGroupPartialCommitIsolatesRejections`、`TestSendGroupTransientPerItemRetriesOnlyMissing`、`TestWindowFeedback` |
| 相册同步与恢复 | `core/album.go`、`core/album_journal.go`；无界非阻塞队列、500 项/批、3 相册并发、已有相册自动解锁 | `TestRecoverAlbumJournal`、`TestAlbumJournal` |
| 多网卡双流、限速与分片换线 | `core/direct.go`、`routes.go`、`nic_windows.go`、`performance.go`、`smart_upload.go`、`frontend/src/NetworkPanel.vue`；控制面固定走 `rules.json`，多网卡仅绑定正文 | `TestDirectMode`、`TestModesAndQuarantine`、`TestSlowAndPreferences`、`TestSharedPacer`、`TestRanges`、`TestNIC` |

例如快速复测核心网络、批量与窗口逻辑：

~~~powershell
go test -count=1 -tags cli ./core -run 'Test(DirectMode|ModesAndQuarantine|SlowAndPreferences|SharedPacer|Ranges|BatchCommit|SendGroup|WindowFeedback|RPCBudget|NIC)'
~~~

接手时先看 `git status --short` 与相关差异，保留用户改动。先复现再改对应模块。报告要区分缓存结果、重新执行的测试、编译结果与实际运行结果。
