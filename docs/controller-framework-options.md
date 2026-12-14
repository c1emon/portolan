# 控制器框架复用评估

**状态：待定。** 当前沿用现有实现。下列选项可以分别评估，尚未决定引入依赖、替换组件或迁移架构。

## 现有分工

Agent 从 Gateway API、Docker、File 或 Nacos 采集快照。Controller 根据声明、授权、归属和目标观测生成计划，再按依赖关系执行并读回验证。即使没有 Kubernetes 集群，Controller 也能处理其他来源。

项目已使用 client-go 和 Gateway API Informer 监听资源，使用 bbolt 持久化状态，通过 Cloudflare SDK 和 miekg/dns 操作 DNS。进一步复用的机会主要在事件调度、失败重试和观测数据读取。

## 可以独立评估的选项

| 现状 | 可复用的能力 | 何时值得重新评估 |
| --- | --- | --- |
| [目标调度](../internal/controller/round.go) 自行维护排队、运行和完成状态 | 已有依赖中的 [client-go workqueue](https://pkg.go.dev/k8s.io/client-go/util/workqueue) 支持按键去重、同键互斥、处理期间重新入队和延迟入队，可脱离集群使用 | 调度并发问题反复出现，或新增目标需要频繁修改队列逻辑时，先比较能删掉多少自研代码。依赖唤醒、单轮尝试限制和观测复用仍需单独处理。 |
| [Gateway API 采集](../internal/source/gatewayapi/watch.go) 由 Informer 事件或定时器触发，再直接向 API Server 发起 List | 从 Informer 本地缓存读取资源，必要时保留远端复核 | 事件密集时若 List 请求量或快照耗时明显增加，先测量请求量和延迟，再比较缓存方案。重点检查缓存未同步、监听断开和重连时是否可能误撤销。 |
| [失败处理](../internal/controller/retry.go) 同时维护退避时间和恢复条件 | 评估 workqueue 的限速器或延迟队列，仅用于允许自动重试的故障 | 退避逻辑跨模块重复或重试调度难以维护时，核对故障隔离范围、退避重置条件和实际重试间隔。 |
| [调和循环](../internal/controller/http.go) 合并定时触发和事件唤醒，协调运行中的任务与退出 | [controller-runtime Reconciler](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/reconcile) 提供调和接口和重新入队机制，[Channel](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/source) 可接收集群外事件 | 若多个独立调和循环开始重复实现生命周期管理，再比较完整框架与单独复用 workqueue 的成本，并验证无集群启动和运行。 |

## DNS 规划可借鉴 ExternalDNS

[ExternalDNS Plan](https://pkg.go.dev/sigs.k8s.io/external-dns/plan) 比较当前记录与期望记录，按策略计算变更。[TXT Registry](https://github.com/kubernetes-sigs/external-dns) 用 TXT 记录标识受管资源。后续调整 DNS 规划或增加发布器时，可对照它的记录匹配、冲突处理和归属模型，评估与 [Portolan 规划器](../internal/plan) 的兼容性。

例如，某条 CNAME 要求先验证 Caddy 入口。即使 DNS 记录本身可以创建，入口尚未验证时仍须等待。更新回执未知时，读到旧值也不能证明请求已经终止。替换 DNS 差异计算时仍需保留这些跨目标和跨轮次的判断。

## 后续决策依据

出现具体问题后，先记录现有实现的维护成本或运行指标，再用最小范围的方案比较收益。若替换组件后仍需维护两套调度状态，或无法保留现有行为，可以继续沿用当前实现。

评估时按改动范围复用[现有集成测试](../tests/integration)，重点核对以下行为。

- 同一目标执行期间收到新声明，变更不会丢失，也不会并发重复写入。一个目标不可用时，其他独立目标仍能推进。
- 来源读取失败或快照不完整时，保留上次有效声明。撤回仍遵循各来源的规则，包括 Docker 服务消失后的宽限期。
- 归属冲突、权限变化、过期确认和未知写入结果继续遵守[发布器合同](publisher-contract.md)。重启后保留未决操作和必要的人工核清步骤。
