# Proposal

## Why

同一入口的多个来源可以共用后端和策略，现有绑定无法限制各自可以声明的域名。接入自动发现前，平台需要能把域名分配到具体来源及监听器。

## What Changes

- 为 Controller Binding 增加可选 `allowedDomains`，支持精确名称和子域范围，省略时兼容旧配置。
- 对 Gateway、File、Nacos 和后续 Docker 来源执行同一检查，隔离被拒声明，保护已有归属。
- 区分同引用下已获准内容和被拒的替换，明确改名退出风险及热加载、重放、移交、接管、撤回及在途操作的授权边界。

## Capabilities

### New Capabilities

无。

### Modified Capabilities

- `domain-publication` 增加绑定级域名授权和授权变化后的调和规则。

## Impact

涉及 internal/plan、internal/controller、配置解码、集成测试及平台配置示例。保持 Format 3、来源凭据及 Publisher 接口。可先于 add-docker-source-provider 独立交付。
