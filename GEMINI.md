# PhotosSmart 开发交接

项目为 Windows x64 便携客户端。先读 [交接记录](skills/photos-smart/references/handoff.md) 和 [技能入口](skills/photos-smart/SKILL.md)，按用户任务选择资料。实际代码和测试优先于历史计划。

当前分支版本 **v1.1.3 (Gemini)**，已完成：
- 按账号共享 RPC 预算与 429 冷却（默认 400 次/分、10% 提交/相册预留）及 4 秒自动消失聚合错误弹窗；
- 三大元数据接口全面批量化：5 档自适应多路批量查重（`5×5`～`1×500`）、逐项解析状态码与 `UploadToken` 回显的 50 项批量提交（支持过期凭据自动清理重传与同批次内存去重）、非阻塞 500 项/批多相册并发写入与已有相册自动解锁；
- 多网卡双流并发加速（Windows `LocalAddr` + `IP_UNICAST_IF` 仅作用于正文传输，元数据入口固定走 `rules.json`）、基于实时总带宽与会话峰值的 16 MiB 分片无损换线、快启动 + 慢降速（丢包只砍 1 路）滑动窗口。

没有用户指示时不要启动上传、访问账号或查看个人媒体。用合成数据和模拟 HTTP 响应复现问题，无需让用户提供私人路径、Cookie 或凭据。

开发前运行 `git status -sb`、`git log -5 --oneline`，保留未提交改动。工具链按 [开发手册](skills/photos-smart/references/develop.md) 选择。常规接手不要求运行发布审计。发布或推送前按 [发布清单](skills/photos-smart/references/release.md) 运行 `audit.py` 检查隐私、版本、许可证与账号归属，绝不提交 `Data`、日志、EXE 或本地测试配置。
