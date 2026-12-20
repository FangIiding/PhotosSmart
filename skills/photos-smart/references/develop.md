# 开发手册

## 按任务选环境

在技能目录运行下列检查。脚本仅调用版本命令和读取常见注册表项，不负责安装。输出包含本机路径，对外分享时删去个人路径。

~~~powershell
./scripts/check-env.ps1 -Mode Run
./scripts/check-env.ps1 -Mode Test
./scripts/check-env.ps1 -Mode Build
~~~

- Run 查 Windows 及 WebView2，无需编译器。下载和检查脚本使用 PowerShell；直接双击 EXE 无需运行脚本。
- Test 查 Go。仅执行后端测试可用 go test -count=1 -tags cli ./...。本项目以 Windows 为目标。CLI 构建标签不覆盖生产 GUI。
- Build 查 Go、Node 和 pnpm。go.mod 声明 Go 1.27.4，frontend/.node-version 推荐 Node.js 24，package.json 的 engines 还允许部分 20、22 和更高版本。按项目验证组合使用 Node 24 和 pnpm 11，避免只看 engines 忽略工具自身要求。脚本输出表示是否匹配参考版本，不匹配时核实兼容性。
- Audit 只查 Python 3 和 Git，All 汇总各项。读取指南或执行客户端无需这两项。Git 用于版本管理，GitHub CLI 只是一种发布方式。

当前终端找不到命令时，检查 Get-Command go.exe,node.exe,pnpm.cmd -All。可传 -GoBin、-NodeBin、-PnpmBin 指定可执行文件所在目录。检查结束会恢复 PATH。构建时需要在执行构建的终端单独设置。例子仅适用于仓库同级有便携 Go 的布局。

~~~powershell
$env:Path = "$(Resolve-Path ../go/bin);$env:Path"
./build.ps1
~~~

跨编辑器开发时优先使用独立安装的工具和用户 PATH，修改后重启相应编辑器。不要将某个 AI 宿主的内部缓存目录作为通用依赖。

## 依赖与构建顺序

在仓库根目录执行 ./build.ps1。首次构建需要访问 Go 和 npm 依赖源，或已有完整缓存，不需要 Google 账号。

1. frontend 下 pnpm.cmd install --frozen-lockfile --ignore-scripts 按 pnpm-lock.yaml 安装。失败先核对版本和网络，不默认删除锁文件。pnpm.cmd run build 先 vue-tsc 再 Vite，生成 frontend/dist。前端使用 Vue 3、TypeScript、Tailwind CSS、Reka UI、Wails runtime。
2. go test -tags cli ./...。Go 依赖由 go.mod 和 go.sum 管理，包括 Wails v3、Koanf、Protobuf、SQLite、Tink、Cobra 与终端界面组件。正常构建不需要另装数据库服务、Wails CLI 或 protoc。生成代码在 generated/，修改协议时另行核对生成方式。
3. go build 使用 production 标签、trimpath 和 Windows GUI 链接选项，输出 bin/PhotosSmart.exe。main.go 嵌入 frontend/dist 和 rules.json。直接从干净目录 go build 若提示没有可嵌入文件，应先构建前端。开发构建不要求和已发布程序逐字节相同。
4. GUI 冒烟验证使用单独目录，检查首次启动、退出、再启动和 Data 目录位置。单元测试不涵盖真实登录和云端入库。

## 代码地图和回归测试

| 修改目标 | 入口和关键约束 | 检查 |
| --- | --- | --- |
| 桌面启动、拖放和界面 | main.go 注册 Wails 服务，frontend/src/App.vue、SettingsPanel.vue、Upload.vue，internal/gui 回传事件 | 新目录启动、拖入已授权样本、取消后可再次操作 |
| 账号和便携存储 | core/configmanager.go、googleauth.go、portable.go、portable_windows.go；保留 DPAPI、目录锁和错误脱敏 | TestPortableWindows、TestGoogleAuthenticationRejectsRedirects |
| 上传与查重 | core/upload.go、sha1calc.go、api.go、album.go，动态照片见 livephoto_upload.go | 分别覆盖重复、失败、普通文件和媒体配对，确认删除选项默认安全 |
| 网络与限速 | core/direct.go、routes.go、performance.go、frontend/src/NetworkPanel.vue | TestDirectMode、TestModesAndQuarantine、TestSlowAndPreferences、TestSharedPacer |
| 分片和恢复 | core/smart_upload.go、checkpoint_windows.go；查询远端确认范围，禁止跳过未确认数据 | TestRanges，另测取消、过期、同文件重启和异常偏移 |

例如仅复测线路及分片逻辑：

~~~powershell
go test -count=1 -tags cli ./core -run 'Test(DirectMode|ModesAndQuarantine|SlowAndPreferences|SharedPacer|Ranges)$'
~~~

接手时先看 git status --short 与相关差异，保留用户改动。先复现再改对应模块。报告要区分缓存结果、重新执行的测试、编译结果与实际运行结果。
