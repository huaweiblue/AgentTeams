# Codex 过程文本消息类型兼容开关

## 背景

Codex runtime 的模型过程文本（推理、commentary、answer preview）通过
`agentteams_codex.tool_progress` 发送为 `m.room.message`，`msgtype` 为
`m.notice`。部分 IM / MindRoom 客户端版本只渲染 `m.text`，会把这类过程消息
显示为“消息类型不支持”，而最终答复（`m.text`）仍能正常显示。

## 兼容开关

Codex 镜像在构建时向 `agentteams_codex/tool_progress.py` 注入一个轻量开关：

| 环境变量 | 值 | 默认 | 说明 |
|---|---|---|---|
| `AGENTTEAMS_CODEX_PROGRESS_MSGTYPE` | `m.notice` \| `m.text` | `m.notice` | 仅影响过程文本消息；其他值回退为 `m.notice` |

开关按配置切换过程文本的 `msgtype`，并在构建补丁中确保 `finish` 的 `end`
块也携带空的 `m.mentions`；同时保留以下协议字段与行为：

- `org.agentteams.progress_only: true`
- `org.agentteams.run` 结构化块与可读 `body`
- `m.mentions: {"user_ids": []}`（包括 `finish` 的 `end` 块）
- `m.replace` / `m.new_content` 流式更新的外层与内层消息类型一致

不修改最终答复（`publish_raw_saved` 仍强制 `m.text`）、工具卡片（原本即为
`m.text`）以及 `bridge.py` 的执行状态通知（仍为 `m.notice` +
`com.agentteams.execution`）。

## 使用注意

- 默认保持 `m.notice`，维持 Matrix“自动消息、不触发回复”的语义，兼容现有
  部署与 AgentTeams dashboard。
- 对于只支持 `m.text` 的 MindRoom/IM 房间，可在对应 Codex worker 上显式设置
  `AGENTTEAMS_CODEX_PROGRESS_MSGTYPE=m.text`。
- MindRoom 会把未带 `io.mindroom.agent_authored` 的普通 `m.text` 视为可行动
  消息。启用 `m.text` 前应确认房间中没有会响应过程文本的 MindRoom agent，
  或在 MindRoom 侧配置忽略规则，避免自动回复循环。
- 该开关是发布流水线对固定 Codex checkout 的临时兼容补丁；上游
  `agentteams-harness-codex` 原生支持同名字段后可移除补丁脚本。

## 验证

- `python3 -m unittest -v scripts/tests/test_codex_progress_compat.py`
  覆盖四处过程文本、`m.new_content`、`finish` end 块空 mentions、默认值/切换值/非法值回退与幂等性。
- `bash -n scripts/release/build-harness-platform.sh` 校验构建脚本语法。
- 真实 MindRoom 展示、是否触发自动回复及流式编辑行为需在部署包含该开关的
  Codex 镜像后做集成验证。
