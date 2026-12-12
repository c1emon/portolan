# Proposal

## Why

Controller 需要跨主机向自建 DNS 发布内网地址和别名。通过标准 DNS UPDATE 和按名称、类型授权的 TSIG 密钥，管理员可以只委托受管记录，省去共享规则目录和全局重载。

## What Changes

- 增加 `rfc2136` DNS 目标，复用现有声明、策略、地址来源、TTL、入口依赖及手动和自动执行方式。
- 对同一区域中的业务记录和专用子树内的 TXT 归属标记做条件更新。按成员持久化归属和未决变更，保护手工地址及受委派子树。
- 多地址 TTL 调整通过现有 apply 一次确认整组。首版地址转 CNAME 需显式分步撤回和发布，避免同名其他记录阻断别名创建时丢失原地址。
- 由 Controller 验证目标身份、签名及写后观测。首版支持可权威读回的 IN 类区域，使用隔离的 Technitium 主区验证互通。

## Capabilities

### New Capabilities

### Modified Capabilities

- `domain-publication` 增加 RFC 2136 目标在既有 Publisher 合同下的授权、读写和恢复要求。

## Impact

- 主要改动在 `internal/publisher/rfc2136` 和 `internal/config`。沿用 `miekg/dns`、Controller 清单、计划器和 CLI，仅按接管及记录集一致性所需调整共享逻辑。
- 启用者需配置可查询的区域身份、受限 TSIG 凭据及 TXT 标记权限。既有目标、Agent、来源格式和历史清单保持兼容。
- 交付通用配置示例和本地互通验证。现场迁移、DNS 集群运维、厂商管理 API 和发布流水线另行安排。
