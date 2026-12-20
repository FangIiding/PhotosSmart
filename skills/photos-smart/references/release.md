# 发布与审计

仅在用户要求检查或发布时进入此流程。只做本地构建时不要求安装 Python 或登录 GitHub。

1. 在仓库根目录核对 git status --short、git remote -v、git var GIT_AUTHOR_IDENT 和 git var GIT_COMMITTER_IDENT。发布前核实当前授权账号和 Git 提交邮箱的对应关系。不要根据项目名猜测 GitHub 用户或隐私邮箱。保留原作者 MIT 许可和项目来源。
2. 只暂存要发布的文件。检查 git diff --cached --stat、git diff --cached --check 和实际内容。账号、会话、Data、日志、测试媒体、缓存和环境配置均不应发布。单独查看未跟踪文件，避免批量加入。
3. 从仓库根目录运行下方命令。独立安装时用该技能的实际脚本路径。Python 脚本只用标准库和 Git，扫描本地引用可达的提交文件及暂存区，另可检查仅含 PhotosSmart.exe 的 ZIP。它不检查未暂存内容、提交消息、远端附件、嵌套归档或所有可能的秘密。报告命中类别，禁止粘贴敏感值。

~~~powershell
python ./skills/photos-smart/scripts/audit.py
python ./skills/photos-smart/scripts/audit.py ./PhotosSmart-portable-Windows-x64.zip
~~~

4. 命中时先人工判断。真实凭据泄露应撤销或轮换，清理本地文件不能撤销历史泄露。改写历史或移动已有标签需另外确认并备份。
5. 发布程序只打包 bin/PhotosSmart.exe。技能 ZIP 保留 photos-smart/ 顶层目录及 agents、scripts、references。新版本发布时先计算 EXE 和 ZIP 的 SHA-256，同步 portable.ps1 中的固定版本与校验值，验证离线安装和错误摘要拒绝路径。不要将新构建摘要替换进旧版本下载配置。
6. 经授权推送后复核远端作者、提交、标签和下载附件摘要。报告实际下载链接以及验证范围。不要把本地生成的文件称为已发布。
