# PhotosSmart 开发交接

项目为 Windows x64 便携客户端。先读 [交接记录](skills/photos-smart/references/handoff.md) 和 [技能入口](skills/photos-smart/SKILL.md)，按用户任务选择资料。实际代码和测试优先于历史计划。

当前发布版 v0.12.0。下一项优先排查查重阶段 HTTP 429。代码尚未实现全局 RPC 限速。没有用户指示时不要启动上传、访问账号或查看个人媒体。用合成数据和模拟 HTTP 响应复现问题，无需让用户提供私人路径、Cookie 或凭据。

开发前运行 git status -sb、git log -5 --oneline，保留未提交改动。工具链按 [开发手册](skills/photos-smart/references/develop.md) 选择。常规接手不要求运行发布审计。发布时按 [发布清单](skills/photos-smart/references/release.md) 检查版本、许可证、账号归属和附件，不要提交 Data、日志或本地测试配置。
