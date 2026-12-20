---
name: photos-smart
description: 在 Windows 上安装、校验、使用和维护 PhotosSmart。用户提到 PhotosSmart、Google 相册智能直传、上传速度与断点排障、从 gotohp 修改版构建或检查该项目的发布隐私时使用。
---

# PhotosSmart

根据请求选择下面的步骤。脚本路径相对于本技能目录，项目路径相对于源码根目录。项目地址为 https://github.com/FangIiding/PhotosSmart 。

## 安装和启动

- Windows x64 需要 WebView2。选择用户可写的独立目录。用 PowerShell 执行 ./scripts/portable.ps1 -Directory <目录>。离线时追加 -Archive <本地ZIP路径>。脚本校验固定版本，拒绝覆盖其他版本，不自动启动。
- 用户要打开程序时运行该目录中的 PhotosSmart.exe。首次点击「添加 Google 账号」，由用户在自己浏览器登录并在本地程序完成手动授权。不要索取、记录或提取 Cookie、令牌、登录截图或 Data 内容。
- 登录页检测失败时分开检查浏览器对 Google 的访问和上传接口 TLS 状态。浏览器可能需要代理。上传仍受系统路由、TUN 和透明代理影响。不能仅凭 TLS 成功断定流量路径。

## 上传与排障

1. 确认用户指定的账号和媒体范围。仅在用户要求上传时拖入指定文件或文件夹。默认保留原件。使用非官方接口，不能保证免配额。先核实账号和云端结果再报告成功。
2. Hashing 是本地 SHA-1 计算，随后才查询远端。查重失败仍可能上传。区分重复、失败和成功计数。
3. 节能、均衡、极速、极限分别最多使用 2/4/8/16 个首选 IP，对应 4/8/16/32 个文件并发。默认极速。单文件顺序发送 16 MiB 分片，增加档位只对多文件有帮助。上行 Mbps 除以 8 得到理论 MB/s。比较相同文件集的稳态速度和失败率。
4. 35 秒无读取进度或连接故障会触发换线，隔离期 2 至 32 分钟。在同一 Windows 用户和原程序目录下用原账号重选未变动的文件，以服务端确认偏移为准。保留 Data/Resume。会话过期可能重传。

## 开发和发布

- 缺少源码时按需使用 git clone https://github.com/FangIiding/PhotosSmart.git 到新目录。先检查 git status 和 README.md。不要把运行数据迁入源码。
- 线路查 core/direct.go、performance.go 和 rules.json，分片查 core/smart_upload.go、checkpoint_windows.go，查重和队列查 core/upload.go，便携存储查 core/portable_windows.go，界面查 frontend/src。保留 TLS 校验、DPAPI 和上游 MIT 许可。
- 使用 Go 1.27.4、Node 24、pnpm 11，在源码根目录执行 ./build.ps1。核对前端构建、go test -tags cli ./... 和 bin/PhotosSmart.exe。只压缩这个 EXE。
- 从源码根目录运行 python <技能目录>/scripts/audit.py [发布ZIP路径]。检查所有本地引用和暂存内容，人工复核 git diff --cached、提交身份与归档清单。命中时停止发布，先区分测试样例和真实数据。已公开的密钥先撤销，改写历史需单独确认。
- 仅在用户要求时推送和发布。核对远端提交和附件 SHA-256。升级固定版本时同步更新 portable.ps1 中的版本和两个摘要。报告未实际验证的部分。
