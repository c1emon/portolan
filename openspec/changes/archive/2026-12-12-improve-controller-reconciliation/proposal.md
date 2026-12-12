# Proposal

## Why

单目标新增 10 个域名的本地测试中，Controller 分别调用了 110 次 Scope 和 Read。目标网络等待还会占用全局状态锁，拖延快照接收，管理员也难以区分来源失联、目标故障和人工待确认。

## What Changes

- 在同一轮复用目标身份和有效观测。Caddy 按服务器读取共享配置并在本地检查名称，继续核对 ETag 和受管路由的实际匹配。
- 将远程 I/O 移出全局状态锁。按物理范围协调变更，在最后一次阻塞预检之后复核身份、授权和目标条件，区分可取消的准备与已派发的操作。
- 分开表达写入结果和恢复方式。统一常规调和、离线探测和候选配置重试的退避，合并重复日志并报告状态变化和恢复。
- 增加管理员只读的 `portolan status` 总览、来源、目标及失败查询，查询无需访问发布目标。

## Capabilities

### New Capabilities

- `controller-operations` 定义调和的工作量、并发、故障隔离、重试和运维状态查询行为。

### Modified Capabilities

无。

## Impact

在 `harden-publication-reconciliation` 后实施，继承其授权、归属和执行结果合同。涉及 Controller 调度、Publisher 观测接口、管理 API、CLI 和测试。保留单进程 Controller、bbolt 和现有部署方式。范围限于发布控制面，不增加业务探测、分布式调度或外部监控依赖。
