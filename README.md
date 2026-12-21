# PhotosSmart

面向 Windows 的非官方 Google 相册批量上传客户端，基于 [xob0t/gotohp](https://github.com/xob0t/gotohp) 修改。项目与 Google 无隶属关系。

[发布页面](https://github.com/FangIiding/PhotosSmart/releases) · [更新记录](CHANGELOG.md) · [Gemini 交接](GEMINI.md) · [架构、实测与待办](skills/photos-smart/references/handoff.md)

## 便携版快速开始

Windows x64 用户只需要 PhotosSmart.exe。放到单独的可写目录，双击启动。依赖系统已有的 [WebView2 Runtime](https://developer.microsoft.com/microsoft-edge/webview2/)，不需要额外下载规则文件、Go、Node.js 或 Python。

点击「添加 Google 账号」并根据中文引导完成授权。当前非官方接口仍需用户首次手动提供授权值，程序不读取浏览器 Cookie。凭据有效时下次启动自动加载。未登录时程序会自动对登录域名和接口进行 TLS 连接检测，不会发送凭据或照片。浏览器登录使用浏览器自己的网络设置，检测结果不能保证登录一定成功。

| EXE 旁的目录 | 用途 |
| --- | --- |
| Data/Accounts | Windows DPAPI 加密的本地账号 |
| Data/Config | 上传偏好与线路设置 |
| Data/Resume | 分片会话、任务快照和相册记录。含敏感数据，请勿分享 |
| Data/Cache | WebView2 运行时缓存，正常退出时尝试清理 |

「清除所有本地账号」经确认后删除此副本的账号和断点，不会删除云端文件或撤销浏览器登录。退出后删除本程序专用目录即可删除本地应用数据。请不要将其他文件存入 Data。异常退出、文件占用或外部浏览器可能留下缓存和系统记录。

旧版数据不会自动导入或清除。从其他电脑或 Windows 用户复制过来的加密文件通常无法解密，请重新登录。只分享程序本身，切勿上传 Data 目录。

## 功能

- 拖放照片、视频和文件夹，支持按文件夹名称创建相册。
- 默认 8 路并发计算 SHA-1，按 5 档自适应批量查重（单次最多 500 项）；命中的重复文件直接跳过上传并同步相册。
- 普通媒体最多 50 项合并提交；非阻塞多相册并发写入，单批最多 500 项。每个账号保留最近一个批次的恢复快照。
- 按账号共享 `photosdata-pa.googleapis.com` 滚动 RPC 配额（默认 400 次/分，60–480 可调），429 自动遵守 `Retry-After` 共享冷却；同类错误弹窗脱敏聚合并在 4 秒内自动消失。
- 四档多文件并发、总上传限速、线路测速、故障隔离和自动换线。
- 每个文件按顺序上传 16 MiB 分片，断线后查询服务端确认的位置。断点会话使用 Windows DPAPI 保护。

| 档位 | 首选 IP 数 | 并发文件上限 |
| --- | ---: | ---: |
| 节能 | 2 | 4 |
| 均衡 | 4 | 8 |
| 极速（默认） | 8 | 16 |
| 极限 | 16 | 32 |

每个地址最多承担两个上传任务。并发数受文件数量和可用线路限制。单个视频只使用一条连接。

## 从源码构建

在 Windows 上准备 Go 1.27.4、Node.js 24 和 pnpm 11。运行图形界面需要 Microsoft Edge WebView2 Runtime。在仓库根目录的 PowerShell 中执行以下命令。

```powershell
.\build.ps1
```

成功后只需分发 bin/PhotosSmart.exe。规则与原项目 MIT 许可已嵌入程序。编译过程不需要登录 Google。

## 使用和恢复

1. 打开 PhotosSmart.exe，在自己的电脑上添加账号。建议先用测试账号和少量文件验证。
2. 选择档位。总限速按 MB/s 计算，填 0 并点击「应用」可取消限速。限速只作用于文件正文。
3. 拖入照片、视频或文件夹。确认云端文件能正常访问前，请保留本地原件，关闭「上传后删除本地文件」。
4. 停止或重启后，使用原账号及相同画质和配额选项，重新拖入原文件。程序按文件内容查找断点。会话过期可能需要从头上传。

默认启用断流换线。连续 35 秒无读取进度或遇到连接故障时，程序暂时隔离该线路，从 2 分钟起逐步延长，最长 32 分钟。复测通过后恢复。短请求测速只作为选线参考。

## 网络与账号风险

- 程序使用非公开服务接口。服务变更、登录失效、上传受限、空间计费或账号限制均有可能发生。项目不保证免配额或无限存储。
- 编译时内嵌的 rules.json 为登录、查重和创建会话指定第三方候选入口。传输地址池见 core/performance.go。使用前请检查这些地址并确认你信任当前网络和配置。程序保留 TLS 域名校验。
- GUI 的上传请求禁用应用层 HTTP 代理，IPv4 出口由系统路由决定。TUN、全局 VPN 或透明代理仍可能接管流量。程序不修改系统代理、hosts 或网卡设置。

## 来源与许可

基于 [gotohp 提交 1ca29b1](https://github.com/xob0t/gotohp/tree/1ca29b157a286f0910b05c5f41c93c156b3340f3)，保留原作者 xob0t 的 [MIT 许可](LICENSE)。本项目新增了 Windows 线路调度、断点恢复、中文操作界面及相关测试。网络规则设计参考了 [Sheas-Cealer](https://github.com/SpaceTimee/Sheas-Cealer) 和 [Cealing-Host](https://github.com/SpaceTimee/Cealing-Host)，没有打包它们的应用或完整规则库。

## Codex 技能

[photos-smart](skills/photos-smart/SKILL.md) 支持便携版安装与校验、登录引导、并发调优、续传排障、源码构建和开发测试。仅在明确要求审计或发布时才运行隐私检查。下载源码后，将整个 `skills/photos-smart` 目录复制到 `~/.codex/skills/` 下，重启 Codex。也可使用下方命令从 GitHub 安装。

```text
$skill-installer 从 https://github.com/FangIiding/PhotosSmart/tree/main/skills/photos-smart 安装技能
```

例如输入「$photos-smart 帮我校验便携版并诊断单个视频上传慢的原因」。技能不包含账号或客户端，安装脚本按需下载固定版本，也可指定离线 ZIP。详见[使用指南](skills/photos-smart/references/use.md)、[传输排障](skills/photos-smart/references/transfer.md)和[开发环境](skills/photos-smart/references/develop.md)。
