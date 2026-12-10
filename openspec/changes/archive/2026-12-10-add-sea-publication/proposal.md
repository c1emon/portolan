# Sea 首条域名发布链路

## Why

Sea 已通过 Gateway API 声明域名并获得 VIP。边界 SNI 和 DNS 仍需重复登记，撤销或迁移时容易遗漏其中一个目标。

## What Changes

- 从标记的 HTTPRoute 和对应 Gateway 生成可追溯的来源快照。
- 由 Controller 选择获准策略，生成目标差异，自动执行或供人工预览和执行。
- 在同一条发布生命周期中验证新增、漂移修复、策略变更、明确撤销及中断恢复。

## Capabilities

### New Capabilities

- `domain-publication`：从来源声明到受管入口和 DNS 对象的发布、验证与清理。

### Modified Capabilities

## Impact

首个来源为 Sea，首批目标为 Caddy、Cloudflare 和 OxiDNS。Go 实现将新增采集、计划和目标适配能力。现有设施提供 VIP 和网络可达性；设备迁移和生产部署另行安排。
