# at-squad：五角色软件交付小队

本文介绍一个基于 AgentTeams 通用能力搭建的示例开发小队 **at-squad**，包括五个角色的职责、MCP 与权限边界、从需求分析到发布回滚的端到端流程、人工审批点以及部署范围。

> **范围声明**
>
> - `at-squad` 不是 AgentTeams 内置的产品模板或功能。本仓库不包含 at-squad 的角色模板、技能清单或部署清单；它是本部署在 AgentTeams 之上配置的一套小队实践。
> - AgentTeams 平台强制的是“每个 Team 的 `workerMembers` 中恰好有一个 `team_leader`”，不会强制五个角色、具体技能、MCP 授权或本文的发布流程。这些约束需要在实例中通过 Worker/Team 资源、MCP 授权、GitHub 分支保护和审批配置落地。
> - 本文中的 Draft PR、精确 head SHA 测试、Jenkins 构建、staging/生产部署与冒烟回滚属于 at-squad 的流程约定，不是 AgentTeams 的内置机制。
> - 本文目前仅提供中文版本。

## 1. 小队定位与协作方式

at-squad 是一个稳定的软件交付小队：由一名 Team Leader 负责拆解与验收，其余成员按职责分别承担分析审查、实现、测试与发布。它复用 AgentTeams 的 Team、Worker、Human、Matrix 房间与 Task 协作能力，不引入额外的平台组件。

协作要点：

- **Team 结构**：Team 的 `workerMembers` 中有且仅有一个 `team_leader`，其余成员为 `worker`。Manager 是可选组件，只与 Team Leader 协作，不穿透到 Team 内 Worker。
- **角色不是 Controller 枚举**：Controller 只区分 `team_leader` 与 `worker`。at-squad 的五个角色是 Worker 的命名、SOUL/技能与 MCP 授权约定，必须由管理员在资源配置中赋予。
- **任务驱动**：每个职责对应独立任务与结果路径；关键产物写入共享任务目录，而不是只留在聊天上下文。
- **人类在场**：人类通过 Matrix 房间和 Dashboard 观察进展，并在 GitHub 合并、发布工具审批和最终交付确认处保留决策权。

基础模型参见 [Single-user and multi-user deployments](single-and-multi-user.md)、[Declarative Resource Management](resource-management.md) 与 [Use Cases](use-cases.md)。

## 2. 五角色与职责

| 角色 | Team 内身份 | 主要职责 | 关键输出与边界 |
|---|---|---|---|
| **Leader** | `team_leader` | 接收人类需求；拆解任务与依赖；分派给 Reviewer、Developer、Tester、Release；跟踪状态并汇总结果；主持验收 | 任务计划、分工与验收结论；不直接实现代码、测试或发布，不替代人类审批 |
| **Reviewer** | `worker` | issue 分析、PR/改动查重、代码与文档审阅、根因判断、验收标准与风险清单；必要时独立复核 | 分析报告、审阅意见与验收要点；只读，不修改代码，不执行合并或发布 |
| **Developer** | `worker` | 按分析结果做最小改动；在临时目录自测；创建 Draft PR；按测试反馈在同一分支追加修复；tester PASS 后标记 ready | `at-squad/*` 分支与 Draft PR、完整 head SHA、改动清单与自测证据；不合并 PR、不推送 `main`/`develop`、不部署 |
| **Tester** | `worker` | 针对 PR 的**完整 head SHA** 拉取并验证；运行约定检查并记录命令与输出；判断 PASS 或 REVISION_NEEDED | 测试报告与精确 SHA 结论；修复后必须对新 SHA 重新测试；不修改实现、不合并、不部署 |
| **Release** | `worker` | 在人类逐次批准后触发 Jenkins 构建；部署到 `at-squad-staging` 与已批准的生产白名单；执行冒烟与回滚 | 构建/部署/冒烟/回滚记录；不绕过审批，不修改 Controller 或其他受保护平台组件 |

说明：

- 上表中的角色名是 at-squad 实例的约定，实际 Worker 资源名可以不同；Controller 不识别这些名称。
- 职责分离是流程约束与授权边界共同作用的结果：Developer 没有合并工具，Tester 没有写入工具，Release 的敏感工具调用需逐次审批，Reviewer 只持有只读权限。
- 各角色产物应保存在对应任务目录或共享任务目录中，并在交接时给出准确路径。

## 3. MCP 与权限边界

### 3.1 平台侧边界

- **MCP 由管理员配置**：Worker 通过 `spec.mcpServers` 声明 MCP 服务（名称、URL、传输方式），由 Admin/Manager 创建和维护。MCP 端点由 Higress 以 per-consumer key-auth 保护，并按 consumer 授权控制访问。
- **凭据不下发给 Agent**：Worker 只持有 GatewayKey；访问外部系统所需的真实凭据由 Higress 在网关侧注入。仓库、任务文件、PR 描述和日志中不得写入 token、密码或真实 MCP URL 查询参数。
- **权限等级**：
  - **L1（管理员）**：管理实例、全部资源与人类；只有 L1 可以使用 Manager 的会话式操作。
  - **L2（团队范围）**：在 `accessibleTeams` 范围内工作，可按授予的 `spec.capabilities` 执行操作；不能写入 `mcpServers` 或 `remoteSkills`（返回 400），因为 MCP 条目会附带网关密钥。Team Leader 对 Worker 配置只读（403）。
  - **L3（Worker 只读）**：仅能只读访问指定 Worker 的输出；MCP URL 会被脱敏为 `scheme://host[:port]/path`。
- **端口暴露**：`spec.expose` 暴露的 Worker 端口没有认证，设计上不适合作为需要鉴权的 staging 或生产入口；应使用带鉴权的 Ingress/Gateway。
- **TeamHarness 工具**：TeamHarness 提供 `health`、`message`、`filesync`、`projectflow`、`taskflow` 等协作工具；它们用于任务、项目与共享文件协作，不替代外部系统的权限控制。

### 3.2 角色工具与权限矩阵

| 角色 | 可用 MCP / 工具（实例约定） | 允许范围 | 明确禁止 |
|---|---|---|---|
| **Leader** | TeamHarness 协作工具（任务、项目、消息、共享文件）；只读观测工具 | 任务规划、分派、状态跟踪、汇总与推进验收 | 直接改代码、测试实现、合并 PR、触发发布 |
| **Reviewer** | `gh-ro`（仓库/文件/分支/PR 只读）、`at-ro`（`k8s_get`、`k8s_logs`、`k8s_events` 只读） | 需求分析、PR 查重、代码审阅、只读集群核对 | 写分支、开 PR、改文件、触发构建或部署 |
| **Developer** | `gh-rw`（创建 Draft PR、向 `at-squad/*` 分支追加提交、标记 ready、PR 评论）、`gh-ro`、`at-ro` | 仅限指定 fork 仓库与目标分支；在 `at-squad/*` 分支提交；单 PR 不超过 30 个文件；提交前自测 | 合并 PR、删除分支/仓库、fork 仓库、直推 `main`/`develop`、强推、触发 Jenkins、部署 |
| **Tester** | `gh-ro`、`at-ro`、任务隔离环境中的测试工具 | 按完整 head SHA 拉取并验证；记录命令、输出与失败复现；编写测试报告 | 直接修改实现、合并 PR、变更发布配置、触发部署 |
| **Release** | 实例发布的 `at-release`、`at-squad-jenkins`、`at-dev` 工具，`at-ro` 只读观测 | 在人类逐次批准后触发构建；部署到 `at-squad-staging` 或已批准的生产白名单；执行冒烟与回滚 | 未经审批调用发布工具；修改 Controller、CRD、RBAC 或平台组件；操作白名单之外的命名空间 |

> **工具名说明**：`at-release`、`at-squad-jenkins`、`at-dev` 是 at-squad 试点实例的发布工具名，需在实例中通过 MCP/工具授权配置；本仓库不定义这些工具、Jenkins job、镜像仓库或生产命名空间。具体 URL、job 名与白名单以运维确认的实例配置为准，不得写入凭据或内部地址。

### 3.3 仓库与分支规则

- **允许的仓库**（以实例授权为准）：`huaweiblue/AgentTeams`（base `main`）、`huaweiblue/agentteams-dashboard`（base `main`）、`huaweiblue/tuwunel-agentteams`（base `main`）、`huaweiblue/element-web`（base `develop`）。
- **新需求**：通过 `github_propose_change` 从 base 分支新建 `at-squad/*` 分支并提交 Draft PR；一个 PR 只解决一件事，最多 30 个文件。
- **修订**：通过 `github_push_files` 向同一 `at-squad/*` 分支追加提交（非 force）；不得另起分支覆盖已有 PR。
- **标记 ready**：仅当 tester 对某个完整 head SHA 给出 PASS、且回读 PR 确认当前 head 仍是该 SHA 时，才可调用 `github_mark_ready`；若 head 已变化，必须重新测试。
- **人类合并**：squad 没有合并工具，也不得尝试绕过。PR 由人类在 GitHub 评审后合并；这是流程约束与 GitHub 分支保护/权限设置共同保证的结果，不是 AgentTeams 的内置拦截。

## 4. 端到端任务流程

```text
人类需求
  → Leader 建任务与拆解
  → Reviewer：issue 分析、PR 查重、验收标准
  → Developer：最小实现、本地自测、Draft PR（at-squad/*）
  → Tester：按完整 head SHA 独立测试（失败则同分支修复并重测）
  → Developer：确认 SHA 一致后标记 ready-for-review
  → 人类：在 GitHub 审阅并合并 PR
  → Release：经 Dashboard 逐次审批后触发 Jenkins 构建
  → Release：部署 at-squad-staging（再按审批部署生产白名单）
  → Release：冒烟验证；失败则回滚
  → 人类：最终交付确认
```

各阶段说明：

1. **需求与任务规划（Leader）**
   - 人类在团队房间提出需求；Leader 创建主任务（`task_kind: main`），拆分为带依赖的执行节点（`task_kind: execution`），并明确每个节点的输入、输出与验收条件。
   - 任务遵循 AgentTeams 的 Task 协议：状态通常为 `planned` → `assigned` → `in_progress` → `submitted` → `completed`，异常分支包括 `revision`、`blocked`、`cancelled`。
   - 提交不等于验收；只有上游结果被接受后，下游节点才应继续。关键产物落入任务输出目录，不依赖聊天文本传递。

2. **Issue 分析与查重（Reviewer）**
   - 先查询相关仓库的全部 PR（`state=all`）以及现有文档/代码，确认没有重复工作或需要复用的既有 PR。
   - 输出分析报告：可引用的事实及来源、影响范围、建议的最小改动文件、验收标准、需要避免的不准确表述与风险。
   - Reviewer 保持只读，不改动仓库、不触发构建。

3. **实现与 Draft PR（Developer）**
   - 在临时目录匿名 clone 目标 fork 并切到最新 base；只修改任务允许的文件，保持最小变更和仓库现有风格。
   - 提交前在本地进行可用工具链的自测（如 `npm run lint`、`npm run build`、`npm test`、静态检查/格式检查）。无法在本地运行的 Go/Rust/pnpm 等工具链，应在 PR 描述和报告中明确标注“未本地验证，需 Jenkins 构建验证”。
   - 用 `github_diff_preview` 检查 diff，确保没有意外文件、构建产物、凭据或大文件。
   - 调用 `github_propose_change` 创建 Draft PR，并在结果中报告：PR URL、PR 编号、仓库与 base/head 分支、**完整 head SHA**、改动文件、实际执行的验证命令与输出、未验证项和风险。

4. **按精确 SHA 测试（Tester）**
   - 读取 PR，确认当前 head 与 Developer 报告的完整 head SHA 一致；检出该精确 SHA（而不是仅按分支名拉取最新提交）。
   - 执行验收检查并记录可复现的命令、输出与结论。
   - 失败时给出 `REVISION_NEEDED` 与具体发现；Developer 在同一 `at-squad/*` 分支追加修复，产生新的 head SHA；Tester 必须对新 SHA 重新测试，旧 SHA 的结论不再有效。
   - 通过时记录 `PASS` 及其验证的精确 head SHA。

5. **标记 ready-for-review（Developer）**
   - 收到 Tester 对精确 SHA 的 PASS 后，回读 PR 确认 `draft` 状态与当前 head SHA 与 PASS 一致。
   - 调用 `github_mark_ready` 将 PR 转为 ready-for-review，并再次回读确认 `draft=false` 且 head 未变化。
   - 如果 head 已变化，不得直接标记 ready，应先要求对新的 SHA 重新测试。

6. **人类在 GitHub 合并（Human）**
   - 人类审阅 PR 后，在 GitHub 上完成合并；squad 不执行合并操作。
   - 合并由 GitHub 权限、分支保护和人工评审共同保障；AgentTeams 本身没有 GitHub 合并工具，也不会自动拦截外部合并。

7. **Jenkins 构建（Release，逐次审批）**
   - 合并后，Release 针对已合并的 commit/tag 触发 Jenkins 构建；每次 `at-release`、`at-squad-jenkins` 或相关调用都需在 Dashboard 逐次审批。
   - 记录构建编号、构建结果、产物/镜像 tag；构建失败即停止并上报，不自动进入部署。
   - 构建使用固定且可验证的镜像 tag，不使用不可追溯的 `latest`。

8. **staging 与生产部署（Release，逐次审批）**
   - 先部署到 `at-squad-staging` 进行验证；确认通过后，再在人类逐次批准下部署到生产白名单。
   - `at-dev` 等部署工具调用同样遵循 Dashboard 逐次审批；每次审批仅对本次调用有效，不代表后续调用自动获准。
   - 不得修改 `agentteams-system` 中的 Controller 或其他受保护平台组件；白名单之外的环境一律禁止部署。

9. **冒烟与回滚（Release）**
   - 部署后检查工作负载状态、Pod 健康、日志、服务/入口健康状况与关键用户路径。
   - 冒烟失败时按预案回滚到上一个已验证版本，记录失败现象、日志片段与回滚结果；回滚操作同样受白名单与审批约束。
   - 若无法安全回滚，立即停止并升级给人类决策，不得继续扩大变更。

10. **人工终验与交付（Leader + Human）**
    - Leader 汇总：PR 链接、合并后的 commit SHA、Jenkins 构建与产物、staging/生产部署结果、冒烟或回滚记录、已知限制与待决事项。
    - 人类确认最终交付后，Leader 才完成主任务；若人类拒绝验收，记录具体问题并创建后续修正任务。
    - 完整交付记录保留在任务目录与 PR/审批记录中，便于审计和复盘。

## 5. 人工审批点

### 5.1 三类审批点

| 审批点 | 发生位置 | 审批人 | 未通过或失败时的处理 |
|---|---|---|---|
| **GitHub 合并 PR** | GitHub Pull Request | 人类评审者 | 提出修改意见后，Developer 在同一 `at-squad/*` 分支追加修复；Tester 对新 head SHA 重新测试 |
| **Release 工具调用（`at-release` / `at-squad-jenkins` / `at-dev`）** | AgentTeams Dashboard 审批卡 | 人类管理员或被授权操作者 | 审批状态为 `pending` → `approved` / `rejected` / `cancelled` / `expired`；拒绝或过期即停止，重试需重新逐次审批 |
| **最终交付人工确认** | 任务房间 / Dashboard | 人类需求方 | 未确认时主任务不应标记完成；记录遗留问题并进入后续修正流程 |

### 5.2 审批卡与运行时语义

- Dashboard 消费运行时消息中的 `content["org.agentteams.approval"]` 审批卡；回答只能是 `approved` 或 `rejected`，并且是**一次性**决定，不会改变默认权限策略，也不会形成永久放行。
- 回执必须匹配房间、运行时发送者、请求 ID 与上下文；在 Matrix 中发送成功只表示“决定已提交”，不代表运行时已接受或工具已执行完成。
- 原生 Tool Approval 会在工具执行前挂起当前 Turn（状态 `waiting_user`）；无效、过期或来自错误用户的响应不能授权工具执行。拒绝、取消或过期时，工具不应执行。
- 任务层的人工等待通过 attention/confirmation 卡片记录；首个有效回答生效。普通聊天消息不能替代结构化审批卡，业务类 `kind=approval` 的回答也不会解除人工专用审批门。
- 每次敏感操作都要独立审批；若运行时适配器或实例未启用对应审批能力，Release 不得假定“默认已放行”，应暂停并上报。

## 6. 部署范围与环境边界

### 6.1 部署范围

| 环境 / 命名空间 | 内容 | at-squad 权限与边界 |
|---|---|---|
| `agentteams-system` | 平台命名空间，包含 Controller、Higress、Tuwunel、MinIO、Element Web 等平台组件 | 仅允许人类批准且在白名单中明确列出的非 Controller 工作负载操作；`agentteams-controller` 受保护，禁止修改、重启或删除；平台升级由运维按发布流程处理，不由 at-squad Release 任意操作 |
| `at-squad-staging` | at-squad 小队 staging 命名空间 | 用于部署待验版本、冒烟测试与回滚演练；入口必须经过带鉴权的 Ingress/Gateway，不能使用无认证的 `spec.expose` |
| 生产白名单 | 经运维和人类确认的指定生产命名空间/工作负载 | 仅在每次审批通过后由 Release 部署；使用固定镜像 tag，严格遵守白名单，不得包含 Controller 或平台基础设施 |
| 其他命名空间 | 白名单之外的所有环境 | 禁止部署或变更；不得尝试绕过审批或扩大权限 |

> `at-squad-staging` 当前可能尚未部署任何工作负载；实际状态以集群实时查询为准，不能把某一时点的空状态当作永久保证。

### 6.2 平台部署基线

- Helm 默认把 Controller、Higress、Tuwunel、MinIO、Element Web 等平台组件部署到 `agentteams-system`；Worker 由 Controller 按需创建。
- 对外只暴露 Higress Gateway；Controller API、Tuwunel、MinIO 与 Higress Console 默认保持私有。
- 生产环境应固定已验证的镜像 tag、启用严格的 LLM preflight，并保持持久化，不要关闭持久化。
- 升级脚本面向单个 release namespace；普通 `helm upgrade` 不会自动更新 CRD 或默认镜像；卸载会清理 CR，删除 Namespace 常会连带删除 PVC。任何 staging/生产变更前都应确认备份与回滚路径。

## 7. 验收与排障清单

### 7.1 验收清单

- [ ] 只修改任务授权的文件；新分支为 `at-squad/*`，PR 为 Draft，且单 PR 不超过 30 个文件。
- [ ] 报告包含 PR URL、仓库、base/head 分支与完整 head SHA。
- [ ] Tester 的 PASS 对应 PR 当前完整 head SHA；标记 ready 后回读确认 `draft=false` 且 head 未变化。
- [ ] PR 由人类在 GitHub 合并；squad 未执行合并、未直推 `main`/`develop`。
- [ ] Release 的每次 `at-release` / `at-squad-jenkins` / `at-dev` 调用都有对应的逐次审批记录。
- [ ] 部署仅发生在 `at-squad-staging` 与已批准的生产白名单；`agentteams-controller` 等受保护组件未被改动。
- [ ] 冒烟通过，或已执行回滚并保留证据；未验证项与风险已如实说明。
- [ ] 仓库、PR、任务产物和日志中不含 token、密码、Secret 或带凭据的 URL。

### 7.2 常见问题

- **MCP 返回 401/403**：检查对应 consumer 是否已授权、是否在 `allowedConsumers` 中；不要尝试通过修改 URL 或写入 `mcpServers` 绕过（L2 也无法修改该字段）。
- **审批卡没有推进**：确认 Dashboard 中存在待处理卡片、请求未过期且房间/发送者/请求 ID/上下文匹配；只在聊天中回复文字不会完成审批。
- **Tester 判定 SHA 不一致**：PR head 在测试后发生变化；必须对新的完整 head SHA 重新测试，不能复用旧 PASS。
- **Release 调用被拒绝或过期**：停止后续步骤并上报；重新执行需要新的审批请求，不能复用已失效的批准。
- **staging 没有 Pod 或入口不可用**：先核对部署事件、命名空间白名单与带鉴权的 Ingress/Gateway；不要改用无认证的 `spec.expose`。
- **需要核对平台状态**：使用只读 `at-ro` 工具查看 Pod、事件与日志，不要直接编辑或重启 `agentteams-system` 中的 Controller。

## 8. 相关文档

- [Use Cases](use-cases.md)：推荐协作模式、软件交付验收要点。
- [Single-user and multi-user deployments](single-and-multi-user.md)：角色模型、L1/L2/L3 权限与 Team 约束。
- [Declarative Resource Management](resource-management.md)：Worker/Team/Human 字段、`spec.mcpServers` 与权限规则。
- [Higress Gateway API Reference](higress-gateway-api.md)：MCP 数据面、consumer 鉴权与 `spec.expose` 说明。
- [Kubernetes Deployment Guide](deployment/kubernetes.md)：平台组件、升级、卸载与生产配置基线。
- [Runtime approval cards](../design/runtime-approvals.md)：审批卡契约、一次性决定与 Turn 生命周期。
- [Task API coordination](../design/task-api-coordination.md)：Task 状态机、提交与验收边界。
- [Kubernetes-native orchestration](../design/k8s-native-orchestration.md)：三层组织模型与 CRD 资源。
- [TeamHarness boundary and contracts](../design/teamharness/boundary-and-contracts.md)：团队技能与 MCP 工具边界。
- [Project workflow API](project-workflow-api.md)：任务、产物与人工等待点接口。
- [Dashboard](dashboard.md)：任务板与待人工处理项。
- [L2 worker-scoped writes](../design/l2-worker-scoped-write.md) 与 [L3 worker-scoped reads](../design/l3-worker-scoped-read.md)：L2/L3 读写边界。