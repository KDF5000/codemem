# codemem Roadmap

> 本文是 codemem 的长期规划和实现边界。任何 coding agent 在开始新功能、重构或架构评估前，都应先阅读本文，再执行 `codemem change status`、`codemem preflight` 和 `codemem context`。

## 1. 产品目标

codemem 是 coding agent 的本地优先、可版本化代码知识层：

- 记录代码事实、证据、问题、答案和人确认的决策；
- 在 agent 开始工作前召回与当前文件和意图相关的知识；
- 在不确定时阻止猜测并请求人确认；
- 让知识可以审计、回滚、跨会话复用，并与 Git code state 关联。

codemem 负责存储、检索和版本管理；coding agent 负责理解代码、提出问题、解释候选方案和执行修改。

## 2. 不可改变的架构原则

1. **不可变内容寻址对象是事实来源**：知识对象使用 SHA-256 地址，写入后不原地修改。
2. **SQLite 只能是可重建索引**：`.git/codemem/index.sqlite` 可以删除，执行 `codemem rebuild-index` 后必须恢复检索能力；SQLite 不是知识事实来源。
3. **事实与推断分级**：`observed`、`inferred`、`human_confirmed` 必须明确区分；推断不能自动升级为事实。
4. **不确定就问人**：存在冲突的 human-confirmed constraint、未解决高风险问题或无法由代码/Git 证明的关键意图时，agent 必须停止并提问。
5. **Agent 优先，codemem 不内置模型**：codemem 不替代 agent 的代码理解，不依赖某一家模型供应商。
6. **本地优先、CLI 优先**：先保证单机、单仓库、单二进制和可审计工作流，再考虑远程服务。
7. **门禁而非软约定**：AGENTS.md 是操作说明；SessionStart、preflight receipt、Git pre-commit 和 CI 共同形成可靠性边界。

## 3. 当前状态：MVP 已完成

已具备：

- Go 单二进制 CLI；
- SHA-256 不可变 JSON 对象和 Knowledge Commit DAG；
- Git code state 关联；
- evidence、claim、question、answer、relation、change 生命周期；
- `context`、`questions`、`explore`、`review-diff`、`preflight`；
- discovery scanner、checkpoint/resume、partial scan、top-K 问题预算、supersedes/invalidation；
- preflight receipt、`check-commit`、`receipt status`、Git pre-commit hook；
- Claude Code、Codex、Trae CLI、pi 的项目级 SessionStart 集成；
- 只读沙箱下的 SQLite 查询；
- confirmed constraint 命中时的 `ask_human` 阻断；
- `change status` 自动展示 active change 的 preflight 结果；
- `codemem doctor`：检查对象完整性、refs、SQLite 可重建索引、binary、hooks、receipt 和目录权限。

Phase 0 已完成第一轮 Trae 效果验证：核心约束召回、代码/Git 核验和冲突阻断均通过。详细结果见 [`docs/evaluations/2026-07-30-traex-01.md`](evaluations/2026-07-30-traex-01.md)。

当前重点不是继续增加存储后端，而是验证 codemem 是否真正改善 agent 的代码理解和决策质量。

## 4. 分阶段路线图

### Phase 0：效果验证（当前阶段）

目标：证明 codemem 能改变 agent 的行为，而不只是让 agent 执行几个命令。

工作项：

- 使用全新 agent 完成 3～5 个真实 coding task；
- 验证已确认约束能被召回并阻止错误方案；
- 验证跨会话能召回 decision、evidence 和 unresolved question；
- 验证 agent 会在无法确认时提问，而不是凭经验猜测；
- 记录调用率、召回准确率、提问准确率、错误修改次数、人工重复解释时间；
- 清理重复 constraint、过期 change 和不应提交的 exports/runtime 文件。

完成标准：至少 3 个任务中，agent 能在修改前正确使用相关知识；出现冲突时至少一次真实停下并向人提问；没有因 SQLite 事实来源判断而产生错误修改。

### Phase 1：工作流可靠性和可观察性

目标：让不同 agent 遵循同一套协议，并让失败原因可诊断。

工作项：

- 已完成：增加 `codemem doctor`，检查对象完整性、refs、索引重建、binary、hooks、receipt 和权限；
- 已完成：`codemem version` / `--version` 和 `verify --json`，支持可达对象、坏引用和孤儿对象诊断；
- 已完成：preflight、doctor、verify JSON 输出带 schema 版本，便于四类 agent 稳定消费；
- 统一 Claude Code、Codex、pi、Trae CLI 的 bootstrap、status、preflight 输出契约；
- 为所有关键命令提供稳定 JSON schema 和版本字段；
- 增加 `codemem doctor`，检查二进制版本、hook、receipt、索引可重建性和权限；
- 让 `codemem verify` 检查对象完整性、refs、DAG、索引重建和孤儿对象；
- 明确 active change 的 finish、取消、过期和恢复流程；
- 增加 CI gate：Go test、race、vet、Windows build、verify、check-commit；
- 处理重复 claim/constraint 的去重和 supersedes 策略。

完成标准：新仓库可以通过一个诊断命令发现安装、hook、权限和索引问题；四类 agent 的核心 JSON workflow 一致。Phase 1 已完成：doctor、verify、版本字段、JSON schema 和跨平台 Windows build gate 均已验证。

### Phase 2：知识质量和检索质量

目标：让 agent 找到“真正适用”的知识，而不是获得更多噪声。

状态：已完成。当前实现提供 scope 归一化与匹配、FTS relevance 排序、confidence/kind/scope 过滤、evidence provenance 展示、inferred 验证警告，以及 human-confirmed claim 冲突检测。AST 级索引经过评估暂不引入：当前 symbol scope 已支持显式记录和检索，跨语言 AST 解析会增加事实推断和兼容性风险，后续仅在固定测试集证明需求后再做。

工作项：

- 改进 scope 匹配：文件、目录、模块、symbol、Git code state；
- 增加 evidence → claim → decision 的可追溯展示；
- 支持按置信度、生命周期、时效性和关系过滤；
- 增加冲突检测：两个 human_confirmed decision 或 constraint 互相矛盾时必须 ask_human；
- 优化 context 的相关性排序和结果摘要；
- 为 inferred claim 显示证明缺口和验证建议；
- 研究 AST/symbol 级索引，但不改变对象事实来源。

完成标准：在固定测试集上，相关知识召回率和冲突识别率达到可接受阈值，并能解释每条召回结果为什么相关。已通过固定测试：scope/relevance、confidence filter、evidence chain、inferred warning、confirmed conflict；`context --json` 返回 confidence、evidence、relevance 和 warning。

### Phase 3：团队协作和可移植性

目标：在不牺牲本地事实来源和审计能力的前提下支持团队协作。

状态：已完成本地协作/可移植 MVP。知识 branch、双 parent DAG merge、objects/refs bundle、manifest digest、导入校验、审计和敏感信息保护均已实现。远程同步采用可审计 bundle 协议，不同步 SQLite 数据库。

工作项：

- 设计知识 commit 的分支、合并和冲突解决；
- 支持知识包导出、导入、签名和审计；
- 明确个人事实、仓库事实和团队确认决策的权限边界；
- 设计可选远程对象同步协议；
- 远程存储只能同步不可变对象和 refs，不能把远程数据库变成事实来源；
- 增加敏感信息扫描和对象上传前的脱敏/拒绝策略。

完成标准：两个开发者可以安全合并知识变更，并保留来源、作者、时间、Git state 和冲突记录。已通过 branch/list、双 parent merge、bundle round-trip、digest audit、敏感信息拒绝和 Windows build 测试。

### Phase 4：规模化和生态

目标：支持大型仓库、多 worktree 和更复杂的 agent 编排。

候选工作项：

- 对象 pack、压缩和垃圾回收；
- 多 worktree 的 active change 和 receipt 隔离；
- 大型单仓库的增量索引和并发读取；
- 更多 IDE/CLI/CI 集成；
- 可选的 dashboard 和审计报告；
- 性能基准：bootstrap、preflight、context、rebuild-index 的延迟和资源上限。

这些工作必须在 Phase 0～2 证明核心价值后再投入。

## Phase 3 完成记录

Phase 3 已完成本地协作和可移植性 MVP：

- `codemem knowledge branch create/list` 管理知识 refs；
- `codemem knowledge merge NAME` 创建双 parent Knowledge Commit；
- `codemem bundle export/import/audit PATH` 只处理 immutable objects 和 refs 关联的 manifest；
- manifest 使用 SHA-256 digest，并保留 repository、head、object list 和 signer metadata；
- bundle import 逐个校验对象 hash，默认扫描并拒绝敏感信息；
- SQLite 不进入 bundle，也不成为远程事实来源。

当前未做云端服务、权限系统和数据库同步；这些属于后续在本地 bundle 协议稳定后的扩展。

## Phase 2 完成记录

Phase 2 已完成。检索仍以不可变对象为事实来源，SQLite 只负责派生搜索索引。新增冲突检测只对相同 scope 下的 human-confirmed constraint/decision 生效，inferred claim 只产生验证警告，不会自动成为阻断事实。

验证包括：`go test ./...`、race test、`go vet ./...`、Windows amd64 build，以及 `codemem context --confidence ... --scope ... --json`。

## Phase 1 完成记录

Phase 1 已完成。验证包括：`go test ./...`、race test、`go vet ./...`、Windows amd64 build、`codemem doctor --json`、`codemem verify --json`、版本输出，以及 Trae CLI 的五类效果验证。当前 `doctor` 在旧 receipt 或 HEAD 变化时会明确失败并要求重新 preflight，这是预期的门禁行为。

下一阶段进入 Phase 2：知识质量和检索质量。

## 5. 明确的非目标

当前不做：

- 把 SQLite 改成唯一知识存储；
- 在 codemem 内嵌 LLM 或自动替人确认决策；
- 在没有效果数据前建设 S3/云端数据库；
- 追求完整代码语义图而忽略可审计性；
- 用自动生成的大量推断替代少量高质量 evidence 和 human-confirmed decision；
- 让 agent 通过绕过 hook、receipt 或 pre-commit 来提高“成功率”。

## 6. 每个新任务的执行协议

任何 agent 接手本项目时：

1. 阅读 `AGENTS.md` 和本文；
2. 运行 `codemem change status`；
3. 如果没有 active change，按用户原始意图创建 change；
4. 对确切文件范围运行 `codemem preflight <files> --json`；
5. 运行 `codemem context <file-or-symbol> --json`；
6. 发现 `ask_human`、冲突 constraint 或不确定意图时，先检查代码、测试和 Git 历史，再向人提问；
7. 完成后运行 `review-diff`、`check-commit`、`verify`，并 finish change；
8. 不得把计划文档、模型推断或旧方案文档当作已确认架构决策。

## 7. 当前下一步

按优先级执行：

1. 补做 3～5 个无 codemem 对照任务，记录行为差异；
2. 扩展四类 agent 的 JSON 契约兼容性测试；
3. 清理重复 constraint，并建立 constraint supersedes/invalidation 规则；
5. 完善 context 相关性和冲突检测；
6. 在上述结果稳定后，再评估团队协作、远程同步和大型仓库性能。

任何新功能都必须说明它属于哪个 Phase、解决哪个已验证问题，以及不会违反本文第 2 节的架构原则。
