# Proposal

## Why

已有 Traefik 的 Docker 环境需要复用业务容器上的域名声明，同时避免重建或发现失败造成入口及 DNS 误撤销。

## What Changes

- 同一镜像增加单来源 Docker Agent，经受限代理读取容器及事件，周期全量校正。绑定 Engine 身份，隔离候选配置状态。
- 支持显式域名和受限 Traefik HTTP Router 规则，聚合副本及共享域名。
- 用 Format 3 Waiting 隔离待确认关联，持久保存有效声明、异常和待撤销进度，支持明确禁用、默认 24 小时宽限和永久保留。
- File Agent 独立维护稳定入口，Controller 决定域名、后端和策略权限。

## Capabilities

### New Capabilities

- `docker-source` 规定发现、解析、生命周期及完整快照行为。

### Modified Capabilities

无。

## Impact

依赖 add-source-domain-authorization 先实施。涉及 cmd/portolan、internal/config、internal/source/docker、Agent 状态、测试及 Compose 示例。复用 Format 3、现有镜像和发布目标。排除 Swarm、运行时路由验证、动态文件解析、其他代理专用标签及多 Provider 进程。
