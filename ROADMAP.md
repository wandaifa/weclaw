# WeClaw 本地 fork 进度

## 当前阶段

本地定制微信桥接运行中；2026-10-07 新增 owner Codex 模型管理，配套后台在相邻 wx-clawbot 项目，完整功能历史见其 ROADMAP.md。版本 1.5.3 已部署。管理员手机已验证图片进入绑定终端；回传已改用指定窗格的 Codex 聊天编号和原生轮次。双窗、本机隔离接收端和全仓竞态验证通过，管理员 13:53 的手机来件已由 4 号终端回答，微信出站 1 条，手机端显示待确认。运行产物 bin/weclaw，默认 Agent 已切为 codex，已完成基于官方 `2.4.10`/`3.0.0-beta-1` 对齐的协议加固（扫码 PIN/重定向/`local_token_list`、CDN `full_url` 与停滞超时、`notifystart`/`notifystop`、`from_user_id` 对齐）、重启防丢入站日志（`InboundJournal` 含重复投递拦截与租约防误删），以及多图与文字合并处理。整条引用用户消息已真机通过，用户消息的部分引用出现次数解析修复已部署，并于 2026-11-19 00:46 owner 微信真机验收通过。1.2.2 取证显示电脑版 4.2.0 固定样本未下发选区，手机端对相同 Bot 消息的短句于 2026-11-20 22:32 真机还原通过；旧手机长文案 MD5 未匹配仍待定位。

## 已完成

- 终端 /snap 无回复修复（1.5.3）：agy 等 TUI 窗格的空白单元在 iTerm2 API 中返回 NUL，微信把含前导 NUL 的消息当空消息丢弃。`SendTextReply` 发送、缓存与落库前统一去掉 NUL，补 `TestSendTextReplyStripsNULBytes`；助手侧同步清洗见 wx-clawbot ROADMAP。

- iTerm2 终端桥接改由用户登录项 `ai.weclaw.iterm-bridge` 托管，使用固定的用户级 Python 环境。助手退出后自动恢复，已验证真实列窗；换机安装与停用步骤见[本机配置指南](docs/local-macos-setup.md)。

- 修复重复投递误删待处理租约与重启后二次回复（1.4.1）：`InboundJournal.RecordBatch` 对已处于 `pending`/`started`/`interrupted` 或持久化 `finished` 集合中的同 `MessageID` 消息不再重复签发 `MessageLease`（仅保留同 ID 从非终态到 `MessageStateFinish` 终态的升级，并清理过期的 `finished` 去重条目）；`Monitor.Run` 跳过 `nil` lease 的重复消息不进入派发；`Handler.HandleMessage` 对非用户或非终态消息改调 `lease.MarkIgnored()`，内存去重分支不再误删活跃租约，补齐单测与模拟端跨重启回归测试。

- iLink 协议加固、重启防丢日志与多图文字合并（1.4.0）：补齐扫码登录 POST `get_bot_qrcode`（`local_token_list` + `--verify-pin`/`WECLAW_VERIFY_PIN`）及轮询状态（`need_verifycode`、`confirmed_but_need_verifycode`、`verify_code_blocked`、`scaned_but_redirect`、`binded_redirect`）；加固 CDN 入站媒体下载（优先 `full_url` 与 `image_item.aeskey`、兼容双格式 AES 密钥、30s 无数据停滞超时）并对齐外发 `from_user_id`；新增 `InboundJournal` 原子保存游标与待处理消息以防重启丢信，接入 `notifystart`/`notifystop` 与轮询错误边界修复；新增 `MultiImageChatAgent` 并支持连续多图与文字在合并窗口内按序单轮发送（部分图片下载失败不阻断其余图片与文字，非 owner 维持严格隔离）。

- 本机已将通过普通用户微信收发测试的账号设为唯一管理员（1.3.1）。管理员按完整微信接口 ID 匹配，通用构建沿用原管理员。

- 共享 Codex 隔离与微信真实收发（1.3.0）：普通用户由独立实例处理，实际会话采用本人工作目录和只读策略，模型回复已由微信接口接受。

- 18011 主服务 API 状态页换肤（1.2.6）：`api/server.go` 同步采用与 18022 后台方案 A 一致的深炭黑精密暗调，去掉旧版 WhatsApp 配色，增加 18022 后台直达入口；`go test ./api`、`make deploy` 与实机页面截屏验收通过。

- Claude CLI 会话跨重启持久化（1.2.5）。`CLIAgent` 通过可配置的 `SessionsPath`（启动入口传入 `~/.weclaw/sessions.json`）原子落盘会话映射，附带权限/人设策略指纹（策略变动自动丢弃旧会话不破隔离），并在 `--resume` 命中失效会话时自动清理并新开会话重试；本机运行配置默认 Agent 已切换为 `codex`。

- 微信 Markdown 报价表、粗斜体、标题和图片展示（1.2.4）。普通 Agent 与终端回复保留表格原有行序，单元格内的转义竖线换为全角，子标题自动编号且保留作者已有编号。正文保留网络图片链接，普通 Agent 回复另发图片。Mac 微信实收「试香纸｜单张」「50」「0.20」三列，嵌套样例无残留星号。

- 手机端引用 Bot 回复中的固定短句真机通过（运行版本 1.2.2）：2026-11-20 22:32:19 下发 partial_text，startindex=0/endindex=1，quotemd5 与预设短句 UTF-8 MD5 一致；22:32:20 日志 resolved=true/source=sent/partial=occurrence-global，22:32:28 bot 准确复述指定句子并发送成功。仅覆盖本次短句，不代表旧长文案问题已解决。

- Bot 回复引用原始字段结构取证（weclaw 1.2.2）：2026-11-19 01:15:44「整条测试」与 01:16:01「片段测试」引用同一条 Bot 回复；解码前 envelope_shape 完全相同，message_shape 仅附言长度不同，完整层级及数组未发现 partial_text 或其他明确选区字段。两次均 source=sent、partial=none。以上仅为电脑端样本；随后 01:25 手机端已下发 partial_text，完整还原进展见进行中。

- 1.2.1 用户消息部分引用修复及 owner 真机验收通过：按官方标记出现次数定位、global/relative 结束计数与 MD5 校验还原片段，失败回退整条。2026-11-19 00:46:00 日志 `resolved=true source=inbound partial=occurrence-global`，00:46:03 回复发送成功，实际回复与唯一 MD5 匹配片段一致；全量 Go、定向 race、20 个解析场景及历史样本回放通过。

- 引用用户自己的整条消息已于 2026-11-19 owner 微信真机验收：source=inbound、partial=none，随后 agent 正常回复。

- 首条入站消息延后欢迎已部署 1.0.2，2026-10-10 owner-only 真实发送验收通过，完成状态阻止重复发送。

- owner 微信真实消息端到端验收通过，turn_context 确认 gpt-6.1-sol/high。

- max/ultra 推理档位校验已支持，owner/shared 的真实 API 保存验证通过，保留旧 none 配置兼容。

- 本机模型管理 API 支持 owner codex、非 owner codex-shared 和共用 claude；owner 配置更新不改变 shared 实例，回归测试通过。
- 模型设置保存及重启持久化通过，实际 Codex app-server 以 gpt-6.1-sol 完成调用。

## 进行中

- 1.5.0 管理员手机已验证图片进入选定 Codex 窗口、第二张图与问题同轮。两图相隔约 15 秒，分两轮提交；两图同轮和等待时切窗仍待手机验收。终端文字答案的微信出站已于 13:53 验证。

- 1.3.5 已部署，待 owner 在手机微信确认前 20 秒的输入停顿和生图提醒。

- Bot 回复手机端旧长片段 MD5 不匹配（待定位）：2026-11-19 01:23:09 整条测试无 partial_text，01:25:20 片段测试下发 start/end/startindex/endindex/quotemd5，引用同一条 Bot 消息；协议字段已能区分。现有解析 01:25:21 为 source=sent、partial=unmatched，回退整条；保存原文及单换行/无换行/CRLF 版本的任意连续片段均未命中下发 MD5，具体原文或校验差异待确认，尚不能验收成功。

## 待办


## 阻塞

- 1.5.2 已核实管理员手机来件、4 号终端回答和单条真实微信出站。手机端是否显示该答案待管理员确认。

## 最近验证

- 2026-12-10，1.5.3 `go test -race ./... -count=1` 全部通过，经 `make deploy` 部署。独立核实 `weclaw --version` 为 1.5.3，`ai.weclaw.bridge` running（PID 9056），18011/health 与 18033/health 均 HTTP 200。助手侧四个窗格 `/sessions/snap` 的 NUL 数均为 0。未主动发微信，手机端 `/snap` 实际显示待管理员确认。

- 2026-12-07，iTerm2 助手固定环境通过 18034 隔离预检后接管回环 18033。向托管助手发送 TERM 后，launchd 自行拉起新 PID，健康检查 200、无凭证列窗 401、带鉴权列出 3 个真实窗格。卸载后重新加载安装副本，独立核实新进程 running 并监听 18033。未重启整机。
- 2026-12-07，首次盘点主服务和管理页的两个 LaunchAgent、CLI 软链接和个人 Codex 双 Hook，三个本机入口均返回 HTTP 200。盘点时 iTerm2 助手由临时 Python 环境手动启动，现已迁移至独立登录项。旧 Session Watch 在本机的启用情况待验。

- 2026-12-07 13:53，管理员绑定 4 号后发「四号回传成功」。请求 a3f634c4 收件于 13:53:29.902；4 号原生轮次 13:53:37.530 完成；13:53:38.157 发往微信，耗时 8.255 秒。核对该轮仅 1 条终端答案出站，授权记录已消费。
- 2026-12-07，1.5.2 通过 go test -race ./... -count=1，按 make deploy 部署。独立核实 CLI 版本 1.5.2、launchd running、本机 /health 返回 HTTP 200。
- 2026-12-07 13:48，同项目同一 Codex 共享后台的两个真实窗格收到相同测试文字，目标窗格同时收到两张随机数字图，按顺序正确读出两组数字。用真实轮次记录回放回调至隔离模拟微信接收端，目标答案 1 条，本机同文 0 条，重复回调 0 条。定向用例另验等待中重绑、同窗改聊、已有草稿和本机插话。
- 2026-12-07 13:14，管理员 13:13:52 绑定 4 号窗口，13:14:07 发「四号窗口收到」，4 号于 13:14:16.098 完成回答，微信答案出站 0 条。已核对输入摘要一致、一次性记录未认领；用该轮真实输入只读回放，守护进程与线程快照中的窗口编号匹配失败，传入实际绑定编号则匹配成功。
- 2026-12-07 12:55，核对管理员 12:53:22 发来的「微信回传测试通过」。服务同时记录 idle_exit，12:53:31 由后台 Codex 发出 1 条回复；该次终端回传数为 0。核实时管理员无绑定，原独立测试窗口仍为 4 号。

- 2026-12-07 11:35，1.5.1 已经 make deploy，独立检查版本和健康接口 HTTP 200。全仓 go test -race ./... -count=1 通过。已备份个人 hooks.json，Codex 官方 hooks/list 显示 WeClaw 的 UserPromptSubmit 和 Stop 钩子均为 trusted、enabled，配置对比确认其余钩子和信任项一致。4 号窗口恢复原 Codex 线程后，直接输入的本机测试在 11:33:27 回答 LOCAL-Q7；同一管理员微信会话无该回答出站。微信发起轮次的单次回传已过自动回归，手机正向验收待确认。

- 2026-12-07 11:19～11:22，管理员微信绑定 4 号 Codex 窗口。第一张图于 11:20:43 到达，窗口单独识别为「商品数据补全」二维码海报；第二张图于 11:20:58 到达，与 11:21:01 的问题合并。窗口识别出 SABAH AL WARD 香水并按两轮顺序作答。消息库中两张附件分别为 87237 和 471329 字节，首次来图后的该会话出站消息数为 0。

- 2026-12-07 11:17，1.5.0 经 make deploy 部署。独立检查 CLI 版本 1.5.0、launchd 运行、18011 健康接口 HTTP 200。全量 go test -race ./... -count=1 通过。模拟微信入口投递至真实 iTerm2 / Codex 0.174.0：先图后字的两图回答为 202599、911480，先字后图为 900039、815556，均与测试图顺序相符。回归覆盖等待时切窗、下载中切窗、Codex 退出、附件未识别、下载失败、同批文件和可选归档不互相覆盖。图片文件名使用毫秒时间与原子创建的唯一后缀。本机微信显示扫码登录，管理员手机收发待验收。

- 2026-12-06 21:11，1.4.1 修复提交前验证：定向竞态测试 `go test -race ./ilink/... ./messaging/... -count=1`（含新增生命周期去重、监控跳过重复消息及 4 项模拟微信端跨重启回归测试）全过，全量 `go test ./... -count=1` 全部 9 个测试包通过；经 `make deploy` 构建并部署上线，独立复验 `weclaw --version` 为 `1.4.1`，launchd 托管运行中（`ai.weclaw.bridge` PID 25077），`18011/health` 返回 HTTP 200。

- 2026-12-06 10:34，1.4.0 全量竞态测试（`go test -race ./... -count=1`，全部 10 个包含新增登录/日志/监控/CDN/多图单测）通过，经 `make deploy` 部署上线；独立核验 `weclaw --version` 为 `1.4.0`，launchd 托管运行中（PID 65935），`18011/health` 返回 HTTP 200。

- 2026-12-06 09:26，本机通过 `make deploy` 将微信桥接从 1.2.5 升级到 1.3.5，构建提交为 `99ec893`。重启后 `/health` 返回 HTTP 200，账号状态与部署前一致，8 个活跃、2 个停用、2 个过期。

- 2026-12-06 01:23，1.3.5 全量竞态测试通过，部署后健康检查返回 HTTP 200，目标 Bot 在线。模拟微信接口在普通回复的第 5.01、11.14、17.78 秒收到取消输入状态。前两次约 2 秒后恢复，第三次停顿期间发完正文后结束。后续停顿间隔为 15～20 秒，生图持续输入及单次提醒的回归测试通过。

- 2026-12-06 01:15，1.3.4 全量竞态测试通过，部署后健康检查返回 HTTP 200，目标 Bot 在线。模拟微信接口按真实时间验证了普通回复首次显示满 15 秒后暂停约 2 秒，再次暂停与上一次相隔 15～20 秒。停顿中发完正文后输入状态结束；生图持续刷新并保留一次 20 秒提醒。

- 2026-12-06 01:07，1.3.3 全量竞态测试通过，本机健康检查返回 HTTP 200，目标 Bot 在线。通过模拟微信接口验证普通慢回复只有输入状态和正文，按生图请求识别的消息满 20 秒才发一次文字提醒，完成即取消输入状态。排队回执测试通过。

- 2026-12-06 00:55，1.3.2 通过 go test -race ./... -count=1 并完成本机部署，目标 Bot 在线，健康检查返回 HTTP 200。模拟微信服务验证了普通文字在合并时即发送输入状态，正式回包等待接口确认时仍每 5 秒刷新，发完取消。20 秒内无文字提醒，超时只提醒一次，连发排队每批只回一次。

- 2026-12-06 00:39，1.3.1 全量竞态测试通过，包括先前受过期快照影响的消息测试。本机与通用构建各自只接受预期管理员。部署后执行 weclaw stop、weclaw start，健康检查返回 HTTP 200，运行中权限接口仅列出新管理员且权限为 full_access，目标 Bot 为 active。

- 2026-12-06 00:25：普通用户的真实提问进入 codex-shared，约 9.5 秒后返回正确答案。数据库、发送日志与当轮 turn_context 一致，工作目录属于该用户，权限为 weclaw-read-only，审批策略为 never。

- 2026-12-06：1.3.0 经全量竞态测试及 make deploy 部署。真实共享模型轮次能读本工作区样本，读取相邻工作区和在只读区创建文件均被系统拒绝；授权可写档只在本工作区成功写入。共享身份未列出 MCP、连接的 App 或个人技能。通过 WeClaw 的实际 Agent 入口验证共享模型返回预期答案。微信服务重载后目标 Bot 状态为 active。

- 2026-12-05：本机 WeClaw 启动服务接入 Shadowrocket 的 127.0.0.1:7890 代理。重新加载后核实桥接和 Codex 子进程均取得三个代理变量。目标 Bot 于 23:44:00 收到微信消息，23:44:04 微信接口接受回包，23:44:19 同步游标更新，18011 健康检查返回 HTTP 200。

- 2026-12-05：本机 main 快进至 1.2.5（f838080）。合并路线图两边的记录，升级前后 5 个未提交 Go 文件的 SHA-256 均一致。全量 Go 测试与 agent、cmd、config、ilink、messaging 五个包的竞态测试通过。经 `make deploy` 后，独立确认 CLI 版本 1.2.5，launchd 桥接进程运行，18011 健康检查及 18022 管理页面均返回 HTTP 200。Claude 会话跨重启已通过自动化测试，微信实聊待验收。

- 2026-12-03：1.2.6 同步重构 18011 状态页为精密工业暗调；`go test ./api -count=1` 通过，`make deploy` 部署后 `weclaw --version` = 1.2.6、bridge running（PID 8835），18011 `/health` 与 `/` 及 18022 后台 `/`、`/assets/styles.css`、`/assets/app.js` 均返回 HTTP 200，Chrome 实机截屏验收通过。

- 2026-12-03：1.2.5 完成 Claude CLI 会话跨重启持久化（5 项单元测试覆盖跨重启恢复、ResetSession 清理、人设/权限变更丢弃旧会话、失效 session 自动重试、多 agent 共存与损坏文件保护），`go test -race ./agent/... ./cmd/... ./config/...` 全通过。本机 `~/.weclaw/config.json` 的 `default_agent` 已改为 `codex`；补建 `/opt/homebrew/bin/weclaw` 软链接后 `make deploy` 一次通过，独立复验 `weclaw --version` 为 `1.2.5`，bridge 运行（PID 37983），日志确认 `default: codex`（codex app-server PID 42902 就绪）且 18011 监听正常。本次未主动发送微信测试消息，真实微信 `/claude` 重启续聊效果留待实际使用验收。

- 2026-11-25 22:48，项目发送函数向原 owner 测试会话发送「微信排版复测」及一张图片。Mac 微信显示「1. 商品检查」「2. 报价明细」，英文 Italic 加粗倾斜、无星号。表格最后一行三列完整，图片链接下方显示独立 GitHub 标志缩略图。定向测试覆盖默认 Agent 和终端两条发送路径，全量 Go 测试及排版定向 race 均通过。经 `make deploy` 补拉，独立复验版本 1.2.4、bridge 运行、18011 健康检查与 18022 页面正常。本次收件端验收为 Mac 微信。

- 2026-11-21：1.2.3 表格换行修正。截图对应原始回复（terminal）表头与分隔行原本连续，旧格式化器及实际发送链路均复现行间插空行；修正后 7 个排版场景、发送集成测试、messaging 包、`go test ./... -count=1` 与 Markdown／终端发送定向 race 均通过。`make deploy` 按预期补拉后成功，独立复验 CLI 1.2.3、bridge running/PID11119，18011 /health 与 18022 页面均 HTTP 200。未主动发送微信；微信实际显示待 owner 验收。

- 2026-11-20 22:32 手机固定短句验收：与电脑版使用同一服务端 Bot 消息，手机明确下发 partial_text；MD5=d7e64c00dfa7fa88f6b3d7c00902741c 与预设短句一致，source=sent/partial=occurrence-global，实际回复准确复述选区。确认手机端 Bot 片段解析并非普遍失败；旧长文案的未匹配原因仍待确认。本次仅补验收文档，无代码或版本变更。

- 2026-11-20 22:21—22:22：电脑版微信 4.2.0/build270390 对同一固定 67 字 Bot 文案做整条及两次片段引用，完整 raw 结构均无 partial_text，均 source=sent/partial=none，片段测试回复仍看到完整三段。不能归因为未升级；下一步手机对同一固定短句对照，当前无代码或版本变更。

- 2026-11-20：确认本机微信 4.2.0/build270390；owner 新入站刷新上下文后，本机 API 固定短文案发送 HTTP200，sent_chunks 独立确认唯一服务端消息记录，待新版电脑版整条／片段引用对照。运行代码及版本不变。

- 2026-11-19 后续排查：对照官方 2.4.10 定位、UTF-8 MD5 与发送缓存路径未见实现差异；用户提供文案 203 字与发送缓存对应 204 字仅差一个 LF，两者 MD5 均未命中，发送前 Markdown 子串也无命中。待确认所贴内容是否完整选区；原始首尾标记值未留存，暂不修改算法或放宽校验。

- 2026-11-19 01:23—01:25 手机端对照：整条引用无 partial_text，片段引用明确包含该字段；同一 Bot 消息被引用。ref-probe 为 startindex=2、endindex=1，quotemd5 已记录；quote 为 resolved=true、source=sent、partial=unmatched，未正确还原片段。只读检查 2416 字原文及三种换行归一化版本的全部连续子串，MD5 均无命中，未据此猜测根因。本轮仅更新调研记录，无运行代码或版本变更。

- 2026-11-19 01:15—01:16 原始结构真机对照：只读日志与数据库核对两条附言、相同被引用消息 ID、两条 raw probe 完整结构及 source=sent/partial=none。独立递归比对 envelope 差异为空，message_shape 唯一差异为 text_item.text 长度 5/4；未发现标准选区字段。原始字符串/数值仅类型长度，未保存未脱敏原始响应，结论限于已识别字段与本次样本。未改代码或版本，探针保持启用。

- 2026-11-19：1.2.2 owner 原始引用字段探针。HTTP 集成测试先在旧实现失败，改后验证未知字段与后续数组元素不丢失、混合批次不记录非 owner 消息、正文/令牌及嵌套字符串数值脱敏、正常响应解析不变；6 类作用域检查、`go test ./... -count=1`、`go test -race ./ilink -count=1` 与独立复核通过。make deploy 后独立确认版本 1.2.2、bridge 运行，18011 /health 与 18022 页面 HTTP 200。未主动发微信，尚待 Bot 回复整条／片段引用采样；本轮不改引用解析算法。

- 2026-11-19 00:46 真机验收：owner 部分引用已下发 partial_text；解析日志 `resolved=true source=inbound partial=occurrence-global`，00:46:02 agent 成功返回，00:46:03 微信回复发送成功。只读数据库逐条核对，被引用原文中唯一匹配 quotemd5 的片段与 bot 实际回复一致。部分引用从待验收移至已完成；本次仅更新验收文档，不改代码或版本。

- 2026-11-19：1.2.1 部分引用修复，20 个解析场景与引用集成测试、`go test ./... -count=1`、引用定向 race 全过；两条历史真实样本 overlay 回放还原 39 字与 6 字片段，均 occurrence-global。make deploy 后独立确认 1.2.1、bridge 运行及本机 API HTTP 200。未主动发微信，部分引用待 owner 真机验收；当前全量测试通过，旧快照测试已不构成阻塞。

- 2026-10-21 提交前：仅包含延后欢迎相关改动的暂存区快照 go test ./... 全包通过，后台 Python 27 项通过；owner 真实发送沿用 2026-10-10 已通过的验收，本次没有发送微信消息。原有无关改动保留。

- 2026-10-10：TestOwnerDeferredLoginWelcomeLive 显式启用后通过，owner 真实欢迎成功，重复调用未再次发送；临时 HOME 存放欢迎状态，真实账号状态未修改，未向非 owner 发测试消息。

- 2026-10-09：扫码流程不再发送欢迎，只保存 .welcome 状态；入站带 token 且通过访问检查后仅给扫码用户欢迎一次，失败等待下一条消息，原消息继续处理。7 项回归与 race 检查通过；cmd/ilink 包测试、构建与 diff 检查通过。部署 1.0.2，现有账号未标记待欢迎。全量测试仍只有原有过期快照测试失败。owner 最后入站为 10 月 7 日，已超过 24h，真实发送待 owner 新消息后验收；没有向非 owner 发测试消息。

- 2026-10-07 收工复验：微信实际回复对应 thread 01a11284-7ad3-7d72-bef0-3fc69d9bbd7b 的 turn_context 为 gpt-6.1-sol/high。回复自述 low 是读取全局 config.toml，未反映 WeClaw 的覆盖配置；后台 High 已实际生效。本次仅补验收文档，不改运行行为、不升版。

- 2026-10-07 提交前：仅包含本次变更的暂存区快照验证通过；WeClaw go test ./... 全包通过，后台 Python 27 项、py_compile 与生成页面 node --check 通过。工作区原有改动保留未纳入提交。

- 2026-10-07：1.0.1 构建部署；agent/api/cmd 与模型定向测试通过；18022 API 对 owner/shared 的 max/ultra 保存成功，另一实例不变，收尾恢复原始 high 配置。

- 2026-10-07：go test ./agent ./api ./cmd 通过；messaging 的 TestOwnerModelConfig 与 TestSetAgentModelConfig 定向测试通过；构建 bin/weclaw 并重启 bridge，API 返回持久化模型，weclaw --version 为 1.0.0。
