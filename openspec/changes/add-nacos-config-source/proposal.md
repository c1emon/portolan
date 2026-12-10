# Proposal

## Why

运维人员需要把现有 File YAML 原样发布到 Nacos，集中维护后端和具体域名声明。配置误删或损坏时，已有服务应继续运行，运维仍能看见失败及最后确认的版本。

## What Changes

- 新增单条配置的 Nacos Agent 来源，启动时读取，随后按周期重读。
- 共用 File 文档校验、规范化和完整快照上报规则，沿用 Controller 的来源授权、版本和归属处理。
- 为该来源提供读取、校验、上报的尝试结果和持久化回执信息。

## Capabilities

### New Capabilities

- `nacos-config-source`：从一个 Nacos 配置项读取声明，安全地处理更新、清空、失败和恢复。

### Modified Capabilities

## Impact

涉及 Agent 配置及入口、File 文档解析、Reporter 状态、运维示例与验证。外部依赖为目标部署的 Nacos 配置读取与鉴权接口。服务发现、多 Data ID 合并、灰度订阅及其他配置中心接入留待后续需求。
