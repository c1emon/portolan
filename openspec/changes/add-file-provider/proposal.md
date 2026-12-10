# Proposal

## Why

File 来源需要独立提供下一跳或引用其他来源的后端。Sea 当前把 VIP 附在每条路由声明中，最后一条路由退出后，其他来源就无法继续跟踪这个 Gateway。

## What Changes

- Agent 从单个 YAML 文件采集完整快照；严格验证显式清空。
- 分离后端地址来源、域名发布归属和引用权限，按依赖重新计算。
- Sea Agent 独立观测指定 Gateway，兼容已有来源配置、版本和受管归属。

## Capabilities

### New Capabilities

- `file-source`：文件采集、解码、失败保留与重传。

### Modified Capabilities

- `domain-publication`：逻辑入口归属、独立后端观测及跨来源解析。

## Impact

涉及 Agent 启动与重载、来源配置、快照协议、Controller 状态和计划生成。复用已有 Publisher、策略及执行确认流程。Git 和 Traefik 的采集实现另行规划。
