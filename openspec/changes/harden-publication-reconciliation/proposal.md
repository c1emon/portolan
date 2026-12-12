# Proposal

## Why

已复现手动清理回退自动执行、缺失策略目标触发全量撤销、争用来源隐式接手、DNS 替代失败导致断档和拒写后 CLI 返回成功。需要在继续添加适配器前统一 Controller 的决策与执行语义。

## What Changes

- **BREAKING** 统一三个来源的独立后端模型。移除 Gateway 内联地址及旧传输格式，要求明确配置 Gateway 后端映射。保留 HTTPRoute 和 File、Nacos 的业务文档格式。
- **BREAKING** 活动策略必须指定非空目标集，全部退役须显式声明。完整快照必须明确给出所有集合。
- 持久化首次归属、清理授权和与发布关联的确认版本。连续上报、重启和撤回重建均不得恢复失效授权。
- 首次创建归属不明且声明已撤回时，提供受限的管理员核清操作，只解除未确认的本地占用。已有受管对象和 RFC 2136 陌生标记不得通过此路径解除。
- 统一手动确认范围。DNS 替换保留未变化和手工成员。可共存时先验证替代成员，互斥切换在每次删除前复核替代授权、入口依赖和名称冲突。
- **BREAKING** 统一手动执行的 HTTP、CLI 与自动调和反馈，明确区分拒写、结果未知、待验证、已验证和冲突。
- 按决策阶段重构计划器和执行器，增加跨 Publisher 行为测试。同步启用平台配置与入站身份授权，在提交前复核调用者权限。

## Capabilities

### New Capabilities

无。

### Modified Capabilities

- `domain-publication` 约束独立后端、快照接收、身份变更、发布归属、清理授权、人工确认与核清、地址替换和执行结果。

## Impact

在 `remove-oxidns-publisher` 后实施。涉及 Agent、Controller、状态库、管理 API、CLI、计划器和三个保留的 Publisher。允许协同更新通信与持久化格式，拒绝无法安全解释的旧状态。保留 File 和 Nacos YAML、Gateway API 声明及现有授权边界。批量调和性能和状态查询另由 `improve-controller-reconciliation` 处理。
