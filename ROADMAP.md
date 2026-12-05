# WeClaw 本地 fork 进度

## 当前阶段

本地定制微信桥接运行中；2026-10-07 新增 owner Codex 模型管理，配套后台在相邻 wx-clawbot 项目，完整功能历史见其 ROADMAP.md。版本 1.2.6，运行产物 bin/weclaw，默认 Agent 已切为 codex，Claude CLI 会话支持带策略指纹校验的跨重启持久化，18011 状态页与 18022 三主题后台已同步重构上线。

## 已完成

- 18011 主服务 API 状态页换肤（1.2.6）：`api/server.go` 同步采用与 18022 后台方案 A 一致的深炭黑精密暗调，去掉旧版 WhatsApp 配色，增加 18022 后台直达入口；`go test ./api`、`make deploy` 与实机页面截屏验收通过。

- Claude CLI 会话跨重启持久化（1.2.5）。`CLIAgent` 通过可配置的 `SessionsPath`（启动入口传入 `~/.weclaw/sessions.json`）原子落盘会话映射，附带权限/人设策略指纹（策略变动自动丢弃旧会话不破隔离），并在 `--resume` 命中失效会话时自动清理并新开会话重试；本机运行配置默认 Agent 已切换为 `codex`。

- 微信 Markdown 报价表、粗斜体、标题和图片展示（1.2.4）。普通 Agent 与终端回复保留表格原有行序，单元格内的转义竖线换为全角，子标题自动编号且保留作者已有编号。正文保留网络图片链接，普通 Agent 回复另发图片。Mac 微信实收「试香纸｜单张」「50」「0.20」三列，嵌套样例无残留星号。

- 首条入站消息延后欢迎已部署 1.0.2，2026-10-10 owner-only 真实发送验收通过，完成状态阻止重复发送。

- owner 微信真实消息端到端验收通过，turn_context 确认 gpt-6.1-sol/high。

- max/ultra 推理档位校验已支持，owner/shared 的真实 API 保存验证通过，保留旧 none 配置兼容。

- 本机模型管理 API 支持 owner codex、非 owner codex-shared 和共用 claude；owner 配置更新不改变 shared 实例，回归测试通过。
- 模型设置保存及重启持久化通过，实际 Codex app-server 以 gpt-6.1-sol 完成调用。

## 进行中


## 待办


## 阻塞

- messaging 全量测试的 TestProjectProgressReplyRecognizesFixedShortQuestions 使用过期项目快照，本次未改该无关测试。

## 最近验证

- 2026-12-03：1.2.6 同步重构 18011 状态页为精密工业暗调；`go test ./api -count=1` 通过，`make deploy` 部署后 `weclaw --version` = 1.2.6、bridge running（PID 8835），18011 `/health` 与 `/` 及 18022 后台 `/`、`/assets/styles.css`、`/assets/app.js` 均返回 HTTP 200，Chrome 实机截屏验收通过。

- 2026-12-03：1.2.5 完成 Claude CLI 会话跨重启持久化（5 项单元测试覆盖跨重启恢复、ResetSession 清理、人设/权限变更丢弃旧会话、失效 session 自动重试、多 agent 共存与损坏文件保护），`go test -race ./agent/... ./cmd/... ./config/...` 全通过。本机 `~/.weclaw/config.json` 的 `default_agent` 已改为 `codex`；补建 `/opt/homebrew/bin/weclaw` 软链接后 `make deploy` 一次通过，独立复验 `weclaw --version` 为 `1.2.5`，bridge 运行（PID 37983），日志确认 `default: codex`（codex app-server PID 42902 就绪）且 18011 监听正常。本次未主动发送微信测试消息，真实微信 `/claude` 重启续聊效果留待实际使用验收。

- 2026-11-25 22:48，项目发送函数向原 owner 测试会话发送「微信排版复测」及一张图片。Mac 微信显示「1. 商品检查」「2. 报价明细」，英文 Italic 加粗倾斜、无星号。表格最后一行三列完整，图片链接下方显示独立 GitHub 标志缩略图。定向测试覆盖默认 Agent 和终端两条发送路径，全量 Go 测试及排版定向 race 均通过。经 `make deploy` 补拉，独立复验版本 1.2.4、bridge 运行、18011 健康检查与 18022 页面正常。本次收件端验收为 Mac 微信。

- 2026-11-21：1.2.3 表格换行修正。截图对应原始回复（terminal）表头与分隔行原本连续，旧格式化器及实际发送链路均复现行间插空行；修正后 7 个排版场景、发送集成测试、messaging 包、`go test ./... -count=1` 与 Markdown／终端发送定向 race 均通过。`make deploy` 按预期补拉后成功，独立复验 CLI 1.2.3、bridge running/PID11119，18011 /health 与 18022 页面均 HTTP 200。未主动发送微信；微信实际显示待 owner 验收。

- 2026-10-21 提交前：仅包含延后欢迎相关改动的暂存区快照 go test ./... 全包通过，后台 Python 27 项通过；owner 真实发送沿用 2026-10-10 已通过的验收，本次没有发送微信消息。原有无关改动保留。

- 2026-10-10：TestOwnerDeferredLoginWelcomeLive 显式启用后通过，owner 真实欢迎成功，重复调用未再次发送；临时 HOME 存放欢迎状态，真实账号状态未修改，未向非 owner 发测试消息。

- 2026-10-09：扫码流程不再发送欢迎，只保存 .welcome 状态；入站带 token 且通过访问检查后仅给扫码用户欢迎一次，失败等待下一条消息，原消息继续处理。7 项回归与 race 检查通过；cmd/ilink 包测试、构建与 diff 检查通过。部署 1.0.2，现有账号未标记待欢迎。全量测试仍只有原有过期快照测试失败。owner 最后入站为 10 月 7 日，已超过 24h，真实发送待 owner 新消息后验收；没有向非 owner 发测试消息。

- 2026-10-07 收工复验：微信实际回复对应 thread 01a11284-7ad3-7d72-bef0-3fc69d9bbd7b 的 turn_context 为 gpt-6.1-sol/high。回复自述 low 是读取全局 config.toml，未反映 WeClaw 的覆盖配置；后台 High 已实际生效。本次仅补验收文档，不改运行行为、不升版。

- 2026-10-07 提交前：仅包含本次变更的暂存区快照验证通过；WeClaw go test ./... 全包通过，后台 Python 27 项、py_compile 与生成页面 node --check 通过。工作区原有改动保留未纳入提交。

- 2026-10-07：1.0.1 构建部署；agent/api/cmd 与模型定向测试通过；18022 API 对 owner/shared 的 max/ultra 保存成功，另一实例不变，收尾恢复原始 high 配置。

- 2026-10-07：go test ./agent ./api ./cmd 通过；messaging 的 TestOwnerModelConfig 与 TestSetAgentModelConfig 定向测试通过；构建 bin/weclaw 并重启 bridge，API 返回持久化模型，weclaw --version 为 1.0.0。
