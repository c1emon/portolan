# Proposal

## Why

现有 OxiDNS 适配器依赖共享规则文件、加载接口和额外的解析探针，维护成本已经延伸到通用调和逻辑。项目尚未投产，也没有近期接入计划，适合现在直接移除。

## What Changes

- **BREAKING** 同一版本宣布弃用并移除 OxiDNS Publisher、专属配置、文件加载与接管逻辑。在查找连接和凭据前识别已移除类型，启动失败或拒绝热加载并沿用有效配置。
- 移除专属的测试替身与操作指南。独立内网组合使用新实例 ID 和覆盖实际声明的 RFC 2136 权威区，验证公网与内网发布计划、手工对象保护和重启恢复。
- 发现旧受管对象或未决写入时明确阻止错误复用。禁止自动迁移、删除外部规则或清空本地数据库。
- 保留归档材料和历史验收事实，标明旧版本范围。

## Capabilities

### New Capabilities

无。

### Modified Capabilities

- `domain-publication` 调整目标选择、模式、入口依赖、退役、回执、物理身份和接管场景，移除 OxiDNS 专属合同。

## Impact

涉及 Publisher、Controller、配置解码、示例、文档及集成测试。现有三个来源与 Caddy、Cloudflare、RFC 2136 的可用组合继续受支持。无新增依赖，无外部环境操作。本变更先于 `harden-publication-reconciliation` 实施。
