# WeClaw 本地 fork 规则

本项目为微信 iLink 与本机 Claude/Codex CLI 的 Go 桥接。遵循相邻 wx-clawbot/AGENTS.md 的安全、权限隔离及精准修改约定。

## 目录约定

- agent/：CLI 与 app-server 协议适配。
- api/：本机管理 API。
- cmd/：启动、配置与命令组装。
- messaging/：微信路由、权限、收发。
- terminal/：iTerm2 终端会话管理、桥接客户端、高危命令拦截与确认状态。
- launchd/：本机服务的 LaunchAgent 模板。iTerm2 助手使用用户级固定 Python 环境，继续运行相邻 wx-clawbot 的桥接脚本。安装和验收步骤记录在 docs/local-macos-setup.md。
- config/、store/：配置与持久化。
- 新目录先写结构约定，不预建空目录。

## 验证

运行改动所在包的 go test，再用 `make deploy` 构建到本项目 bin/weclaw（/opt/homebrew/bin/weclaw 的实际软链接目标）并重启。不得手动 `go build` 后只 `weclaw restart` 一次：本机无签名证书，二进制为 ad-hoc 签名，每次重编译签名指纹都会变，launchd 首次拉起会因 macOS 启动约束被杀（日志 `OS_REASON_CODESIGNING | Launch Constraint Violation`），约 10 秒后 BTM 重新登记（`invalidateLaunchItem`）才能启动；`make deploy` 会检查并补拉。2026-10-22 两次部署因此中断 bridge。全量测试存在历史失败时如实报告。不得放宽 owner/非 owner 隔离。模型设置分别允许 codex（owner）、codex-shared（非 owner）和 claude（共用）。

## 共享 Codex 权限

普通用户的 codex-shared 使用独立 CODEX_HOME、用户工作目录和显式权限策略。只读档仅允许读取该用户工作目录及工具运行所需的基础文件，可写档只增加该用户工作目录的写权限。策略缺失、不受支持或生效结果不符时，拒绝该次调用。通过临时样本验证可读范围和写入边界后，再用已授权账号在微信验收。 共享实例用独立 HOME 发现技能，禁用个人连接器。codex-shared-home/bootstrap 是进程启动用的空目录。共享来件副本放在用户工作目录的 .weclaw-inbound 下，按现有媒体保留期清理。

## 本机管理员

每个构建只接受一个完整的微信用户 ID。config/owner_id.default 保存仓库默认值，当前工作区可用不进 Git 的 config/owner_id.local 覆盖。本机覆盖仅在编译时生效，修改后按项目流程验证和部署。分发使用干净检出构建。本机身份不通过微信、运行时配置或管理 API 设置。

## 终端图文

管理员绑定 Codex 终端后，普通文字与图片沿用当前合并窗口；控制指令立即结束等待。图片须在绑定窗口显示为附件后才提交，切换或失去目标时提示管理员。其他终端不接收图片。入站图片须原子创建独立文件，多个附件保持收件顺序。

Codex 回传只接受管理员微信实际提交的轮次。提交时将一次性编号关联到 Codex 线程与轮次，结束时核对当前绑定并消费一次。切窗、未匹配、本机输入或重复事件不得外发。本机 Hook 仅向固定的本机回环接口提交匹配的结果。

共享 Codex 后台的环境变量不能证明窗口归属。通过目标窗格内 Codex 自带的状态面板核对聊天编号，只在空闲输入框操作。回答结束后须再次核对实际窗格与聊天编号；无法确认时保留本机内容。日志使用毫秒时间和请求编号缩写关联各步。

重复选择同一窗格保留正在合并或提交的图文与待回传轮次。按实际窗格 ID 核对编号；过时或无效的编号提示刷新。切窗、退出或核实同窗已换聊后，旧回答只留本机。终端启动指令只发往已确认的 shell，当前已运行目标程序时仅回复状态。

## 版本

版本唯一事实源为 VERSION，格式为主版本.次版本.修订号；构建用 -ldflags 写入 cmd.Version，CLI --version 展示。此前构建只标 dev，本次建立首个可追踪版本 1.0.0。

## 登录欢迎消息

扫码确认后不得立即发送欢迎。待欢迎状态保存在 accounts/{规范 bot_id}.welcome（只含扫码用户 ID，完成后为空），不修改凭证结构和数据库 schema。只有扫码用户的首条有效消息通过访问检查且带 context_token 时才发送欢迎；成功后完成标记，失败留待下一条消息，不连续重试。旧账号不自动补发。真实测试只允许 owner。
