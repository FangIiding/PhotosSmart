# PhotosSmart 开发交接

项目为 Windows x64 便携客户端。先读 [交接记录](skills/photos-smart/references/handoff.md) 和 [技能入口](skills/photos-smart/SKILL.md)，按用户任务选择资料。实际代码和测试优先于历史计划。

当前本地分支版本 v1.0.0 (Gemini)，已完成按用户共享 RPC 预算（429 冷却、10% 提交/相册预留）、5 档自适应批量查重（最高 500 项/RPC）、非阻塞 500 项多相册并发写入、已有相册自动解锁与 4 秒聚合错误弹窗。没有用户指示时不要启动上传、访问账号或查看个人媒体。用合成数据和模拟 HTTP 响应复现问题，无需让用户提供私人路径、Cookie 或凭据。

开发前运行 git status -sb、git log -5 --oneline，保留未提交改动。工具链按 [开发手册](skills/photos-smart/references/develop.md) 选择。常规接手不要求运行发布审计。发布时按 [发布清单](skills/photos-smart/references/release.md) 检查版本、许可证、账号归属和附件，不要提交 Data、日志或本地测试配置。
