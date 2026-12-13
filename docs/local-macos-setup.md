# WeClaw 本机配置与恢复指南

核对日期为 2026-12-07，本机运行版本为 1.5.2。换机时需要同时找回两个项目：`~/AiCodeProjects/weclaw` 提供微信主服务和终端桥接的登录项模板，`~/AiCodeProjects/wx-clawbot` 提供管理页和 iTerm2 桥接脚本。下文的 `~` 指运行这三项服务的 macOS 登录用户。

## 先判断哪一段出了问题

| 现象 | 先查哪里 | 本次实测 |
| --- | --- | --- |
| 微信普通对话没有回复 | 主服务 `127.0.0.1:18011/health`，再看账号状态、Agent 路由和主服务错误日志 | HTTP 200，`ai.weclaw.bridge` 为 running |
| 微信能用，管理页面打不开 | 管理页 `127.0.0.1:18022/`，核对相邻项目和 viewer 的启动文件 | HTTP 200，`ai.weclaw.viewer` 为 running |
| 微信无法列出或绑定 iTerm2 窗口 | 先看 `ai.weclaw.iterm-bridge`，再查 `127.0.0.1:18033/health` 和 iTerm2 Python API | 助手退出后自动恢复，健康检查 HTTP 200，带鉴权读到 3 个真实窗格 |
| 问题已进入 Codex 窗口，答案没回微信 | 核对个人 Codex 的两个 Hook、命令软链接、绑定聊天编号和本轮请求编号 | 历史真机记录有一次微信出站；手机显示仍待确认 |

三个 HTTP 检查只验证各自的本机入口。微信收发是否成功，要把同一轮入站、终端回答和微信出站对上，再看手机实收。

## 主服务与管理页如何启动

| 项目 | 本机有效配置 |
| --- | --- |
| 主服务启动文件 | `~/Library/LaunchAgents/ai.weclaw.bridge.plist`。工作目录为 `~/AiCodeProjects/weclaw`，执行该项目的 `bin/weclaw start --foreground`。 |
| 命令入口 | `/opt/homebrew/bin/weclaw` 是指向项目 `bin/weclaw` 的软链接。终端命令和 Codex Hook 都依赖它。 |
| 主服务环境 | plist 显式设置当前用户的 `HOME` 和 `PATH`。PATH 开头依次为 `~/.local/bin`、`/opt/homebrew/bin`、`/opt/homebrew/sbin`，实际 plist 使用展开后的绝对路径。 |
| 代理 | 主服务 plist 中 `HTTP_PROXY`、`HTTPS_PROXY` 均为 `http://127.0.0.1:7890`，对应本机 Shadowrocket。`NO_PROXY` 包含 localhost、两个回环地址、局域网等例外。完整列表以已安装的主服务 plist 为准。 |
| 管理页启动文件 | `~/Library/LaunchAgents/ai.weclaw.viewer.plist`。工作目录为 `~/AiCodeProjects/wx-clawbot`，通过 `/usr/bin/python3` 执行其中的 `scripts/chat_viewer.py`。页面资源在 `scripts/viewer_web/`。 |
| 启动时机与日志 | 两份 plist 都设置了 `RunAtLoad`、`KeepAlive`，属于用户登录后的 LaunchAgent。日志在 `~/Library/Logs/weclaw/`，主服务优先看 `launchd.err.log`，管理页看 `viewer.err.log`。 |

恢复时先对照已安装的 plist 和两个项目各自的 `launchd/` 模板。旧模板中有 `/Users/devliang/AiCodeProject`，本机实际目录是 `~/AiCodeProjects`，并且主服务后来单独加过代理。先核对程序路径、工作目录、日志目录、HOME 和代理，再加载服务。源码更新沿用项目的 `make deploy`，它会处理本机重新编译后首次启动可能触发的 macOS 签名约束。

## 微信账号、模型与本地数据

| 位置 | 保存什么、恢复时怎么处理 |
| --- | --- |
| `~/.weclaw/config.json` | 本机默认 Agent 是 `codex`。管理员 Codex 和普通用户的 `codex-shared` 都用 `/opt/homebrew/bin/codex app-server --listen stdio://`；Claude 用 `~/.local/bin/claude`，配置模型为 `sonnet`。两个 Codex 条目当前均未显式指定模型和推理强度。 |
| 同一配置文件里的默认项 | 当前未显式设置访问模式，按此版本代码取 `public`；普通用户默认走 `codex-shared`，默认不允许自己切换 Agent。消息合并使用默认值，空闲 3 秒、最长 10 秒、最多 10 条或 4000 字符。媒体保留 180 天。 |
| `~/.weclaw/accounts/` | 每个微信账号的登录凭证、同步状态和欢迎状态在这里。`.sync.json` 保存同步游标及待处理消息，`.welcome` 记录待欢迎状态。凭证失效时用 `weclaw login` 扫码。保留现有账号时应私下备份整个目录。 |
| `~/.weclaw/weclaw.db` | SQLite 消息库，管理页从这里读记录。在线备份使用 SQLite 一致性备份；本机运行期间同时存在 `-wal` 和 `-shm`。 |
| `~/.weclaw/workspace/`、`~/.weclaw/workspaces/`、`~/.weclaw/personas/` | 分别保存公用工作目录中的来件、按用户分开的工作区和本地人设。共享来件副本在对应用户工作区的 `.weclaw-inbound/`。 |
| `~/.weclaw/codex-shared-home/` | 普通用户专用 `CODEX_HOME`，含独立配置和会话。主服务启动时准备此目录；本机的 `auth.json` 是指向个人 `~/.codex/auth.json` 的软链接，`bootstrap/` 用作启动目录。换机先完成个人 Codex 登录，再核对共享实例的链接、独立 HOME 和用户工作区。 |
| `~/.weclaw/sessions.json` | 代码约定的 Claude 会话续接记录。本次盘点时文件未出现，按实际是否产生会话处理。 |
| 配套项目的 `data/` | `weclaw_identity_map.json` 保存账号与用户的关联台账，`weclaw_user_notes.json` 保存用户备注。换机需要保留备注时，将它们作为个人数据备份。 |

还有一项位于仓库内、但 Git 克隆不会带走：`config/owner_id.local`。本机已有这个文件，唯一管理员 ID 在**构建时**读入。迁移应先私下恢复或重新核定该值，再构建。普通用户继续使用自己的工作目录和权限档。本文仅记录凭证和身份文件的位置。

## iTerm2 桥接与 Codex 回传

1. **让 WeClaw 找到终端。** 本机 iTerm2 偏好 `EnableAPIServer` 为 `1`。助手运行相邻项目的 `scripts/iterm_bridge.py`，连接 iTerm2 后在回环地址监听 18033，并写入 `~/.weclaw/iterm-bridge.json`。文件含地址、进程号和桥接令牌，重建时由助手重新生成。
2. **登录时自动启动。** 用户图形登录后，`ai.weclaw.iterm-bridge` 使用固定的 `~/.weclaw/iterm-venv/bin/python` 启动助手。若 iTerm2 尚未运行，启动命令会在后台打开它；若助手退出，launchd 会重新启动，连续启动的节流间隔为 15 秒。临时希望保持 iTerm2 关闭时，先按下文停用助手。日志在 `~/Library/Logs/weclaw/iterm-bridge.log` 和 `iterm-bridge.err.log`。
3. **让 Codex 上报两类事件。** 个人 `~/.codex/hooks.json` 的 `UserPromptSubmit` 和 `Stop` 各有一条 `command` 类型的 Hook，命令都是 `/opt/homebrew/bin/weclaw codex-hook`，超时均为 12 秒。前者认领微信提交的轮次，后者取回该轮答案。两条 Hook 与其他个人 Hook 并存；迁移时合并到对应事件，在新环境核对各自已启用、已信任。信任状态位于个人 `~/.codex/config.toml` 的 `hooks.state`。原机还有一份改动前的 `hooks.json.before-weclaw-*.bak`。
4. **选择窗口。** 管理员在微信发 `/ls`，收到列表后 60 秒内直接回数字，例如 `2`。输错编号可以在剩余时间内重选。选中、发送其他内容、超时或服务重启后，数字恢复原用途。也可直接发 `/use 2`。编号变化时重新发 `/ls`。指令名不区分大小写，`/Ls` 和 `/LS` 都会列窗。路径和正文保留大小写。要把字面量 `/Ls` 发给已绑定的终端，使用 `//Ls`。

   发送超时后，WeClaw 最多用两秒核对原窗口的 Codex 输入框，不自动重发或清空草稿。发 `/snap` 查看进度，若有草稿，先在电脑上核对并处理。输入框为空也无法证明提交成功，核对结果后再决定是否重发。

   新建或切换窗口成功后，底部提示空闲超过 30 分钟自动解绑。解绑不会关闭终端窗口，也不会到点主动发微信。超时后的首条普通图文或 `/snap` 由 WeClaw 直接提示，不交给模型或终端。按提示发 `/use 编号` 或 `/ls` 后回复数字，重新绑定后请重发未提交的内容。直接发 `/ls` 会将超时提示合并到列表里。已核实仍在运行的 Codex 微信任务会续时。

   用 `/snap` 查看当前屏幕。可识别的回答小标题会去掉 `###` 并在块外加粗，各段正文可单独横滑、复制。普通终端输出、日志和代码保留整块显示，缩进、空行和列间距不变。长屏分条时，操作提示只出现在最后一条消息的块外。
5. **重新绑定后验证。** `~/.weclaw/terminal_state.json` 记录管理员绑定及待回传的轮次。主服务从该窗格的 `/status` 核对聊天编号，Hook 只向本机 18011 的 `/api/internal/terminal/result` 回调。微信提交成功后应收到一条带窗口信息的回执，正式答案只回一份。长任务在第 1 分钟及此后每 5 分钟核对窗口状态并提醒。重复选同窗保留提醒，切窗或退出后停止。电脑直接输入的提问留在电脑上。

### 换机安装与停用终端桥接

安装副本位于 `~/Library/LaunchAgents/ai.weclaw.iterm-bridge.plist`。前提是本机已安装 iTerm2、启用 Python API，并能从相邻项目找到桥接脚本。下列命令供**新机器首次安装**，从 WeClaw 项目根目录执行。当前机器已安装。本机迁移时从原先能工作的环境离线复用三个依赖；在新机器上可以按相同版本重建。

```sh
/opt/homebrew/opt/python@3.13/bin/python3.13 -m venv "$HOME/.weclaw/iterm-venv"
"$HOME/.weclaw/iterm-venv/bin/python" -m pip install 'iterm2==2.33' 'protobuf==7.36.2' 'websockets==17.4'
mkdir -p "$HOME/Library/Logs/weclaw" "$HOME/Library/LaunchAgents"
python3 - <<'PY'
import plistlib
from pathlib import Path

home = Path.home()
name = "ai.weclaw.iterm-bridge.plist"
config = plistlib.loads((Path("launchd") / name).read_bytes())
for key in ("StandardOutPath", "StandardErrorPath"):
    config[key] = config[key].replace("__HOME__", str(home))
with (home / "Library/LaunchAgents" / name).open("xb") as out:
    plistlib.dump(config, out, sort_keys=False)
PY
plutil -lint "$HOME/Library/LaunchAgents/ai.weclaw.iterm-bridge.plist"
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/ai.weclaw.iterm-bridge.plist"
```

暂时停用用 `launchctl bootout "gui/$(id -u)/ai.weclaw.iterm-bridge"`。再次启用用上面的 `bootstrap`。两步紧接执行时，若遇到错误 5，先用 `launchctl print` 确认旧任务已经卸载、用 `lsof -nP -iTCP:18033 -sTCP:LISTEN` 确认端口已释放，再执行一次 `bootstrap`。在新机器上若 iTerm2 或 macOS 请求自动化授权，按本机提示确认后再验证列窗。

**本机验收（2026-12-07）。** 在隔离端口 18034 先验证新环境，再将 18033 交给 launchd。正式助手收到 TERM 后，未手动启动，PID 由 9367 变为 9454；健康接口返回 200，无凭证列窗返回 401，带鉴权列出 3 个真实窗格。另行卸载并重新加载 plist 后，独立查到新 PID 9560 处于 running 并监听回环 18033。这一轮覆盖了助手退出和登录项重新加载；整机重启、重新登录后从手机列窗仍待实测。

模板见 [iTerm2 助手 LaunchAgent](../launchd/ai.weclaw.iterm-bridge.plist)。

## 从早期配置到当前机器

| 时间 | 已有证据及今天的用法 |
| --- | --- |
| 2026-07-17～07-18 | 相邻项目记载从 OpenClaw 切到 WeClaw，本仓库有首版 Codex 图片处理和 launchd 前台启动的记录。旧文档中的 `~/.openclaw-backups/pre-weclaw-20260717/` 在当前用户目录下未找到。 |
| 2026-07-25～07-27 | 旧机验证过 Claude Session Watch 权限确认和选择题。相邻项目仍保留 `session_watch_hook.py`、`session_ask_hook.py`、`session_confirm.py`、`session_answer.py`。本机个人 Claude 设置里未找到这两条脚本的直接注册，`~/.claude/session-watch/` 也未出现。旧规则里的脚本绝对路径仍指向旧用户目录；该功能在当前机器是否可用待验。 |
| 2026-10～11 | 管理页增加管理员与共享实例独立模型设置，11 月加入 iTerm2 桥接。历史记录中出现过的模型档位仅对应当时的调用；现值见上面的本机配置表。配套仓库也保留旧的 `terminal_codex_stop_hook.py`，当前个人 Codex 配置使用 Go 命令 `weclaw codex-hook`。 |
| 2026-12-03～12-06 | 本机补齐 CLI 软链接，默认 Agent 改为 Codex；随后为主服务加代理，并验证共享用户工作区与管理员隔离。可在本机找到代理改动前的 bridge plist 备份及共享配置改动前的 config.json 备份。 |
| 2026-12-07 | 版本 1.5.2 改用指定窗格的聊天编号和原生轮次。项目记录已确认管理员来件、目标窗回答、一次微信出站。手机端显示、两图同轮与等待时切窗的手机验收仍待确认。 |

## 复核命令

以下命令只读配置和服务状态，不会发送微信消息。

```sh
weclaw --version
readlink /opt/homebrew/bin/weclaw
launchctl print "gui/$(id -u)/ai.weclaw.bridge" | grep 'state = running'
launchctl print "gui/$(id -u)/ai.weclaw.viewer" | grep 'state = running'
launchctl print "gui/$(id -u)/ai.weclaw.iterm-bridge" | grep 'state = running'
for url in http://127.0.0.1:18011/health http://127.0.0.1:18022/ http://127.0.0.1:18033/health; do
  curl --noproxy '*' --max-time 3 -sS -o /dev/null -w '%{url_effective} %{http_code}\n' "$url"
done
defaults read com.googlecode.iterm2 EnableAPIServer
```

历史依据见本项目的 [ROADMAP](../ROADMAP.md)、[本地 fork 早期记录](../LOCAL_FORK.md)，以及相邻项目的 `README.md` 和 `ROADMAP.md`。恢复后可按本页从上往下检查，分别记录本机入口、实际微信出站和手机实收结果。
