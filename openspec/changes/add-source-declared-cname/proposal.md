# Proposal

## Why

File 和 Nacos 目前只能通过平台固定的 CNAME 目标发布别名。业务需要复用同一项授权来指定不同目标，有时还需要确认受管服务的后端，并让入口按别名的 SNI 转发。

## What Changes

- 在发布条目中增加与 `backend` 互斥的 `cname`。普通别名可指向外部或暂未解析的域名，无需后端。固定目标策略保持原有语义。
- 可选 `requireBackend` 校验同一逻辑入口、同一解析视图内的直接目标，允许跨来源。已授权依赖暂缺可自动恢复，越权替换须获准后重报。
- 可选 `inheritRoute` 要求显式打开上述校验，并独立验证别名来源的后端和入口权限。为别名生成独立 Caddy 规则，验证通过后再发布依赖它的 DNS。
- 保留记录归属、显式接管、冲突防护和手动确认。两项开关默认关闭。证书、下游 Host 配置和多级路由继承不在范围内。
- **BREAKING（仅启用新语义后的本地数据库）** 首次保存别名相关状态后，旧版必须拒绝读取该库。网络快照仍使用 Format 3。

## Capabilities

### New Capabilities

无。

### Modified Capabilities

- `file-source` — 扩展声明语法、组合校验和完整快照版本语义。
- `nacos-config-source` — 支持相同声明、更新和失败保留行为。
- `domain-publication` — 扩展 DNS 策略、后端授权、依赖解析、入口执行与恢复。
- `controller-operations` — 约束后台跨目标调和、未决写入和持久化版本兼容性。

## Impact

涉及 File 与 Nacos 共用的解码器、Agent 快照、Controller 的配置校验和授权、计划与重试，以及 Cloudflare、RFC 2136 和 Caddy 的集成测试。复用当前 Publisher，保持原有后端发布、固定 CNAME 和未启用新字段的来源兼容。先升级 Controller，再启用新声明。
