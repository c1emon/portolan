# Sea 域名发布设计

## Context

Sea 的 HTTPRoute 可引用其他 namespace 的 Gateway。域名与逻辑入口来自已接受的路由关系，VIP 来自 Gateway 状态，公网解析地址来自平台。三者分别变化。

## Goals / Non-Goals

首期用 Go 实现一条从 Sea 快照到真实目标适配器的链路，Publisher 可先在 Controller 侧执行。远程执行协议、Docker 来源及设备迁移留到对应阶段。

## Decisions

### Go module 与目录边界

采用仓库根目录单一 Go module `github.com/c1emon/portolan`。首期构建一个 `portolan` 二进制，按命令启动 Agent、Controller 或管理客户端。Agent 和 Controller 可以部署在两台机器上。下表是实施时的文件归属；每个目录随其第一个实际调用方创建。

| 路径 | 职责与代表性内容 |
| --- | --- |
| `cmd/portolan/` | `main.go` 处理参数、信号和退出码，按角色装配依赖。`plan`、`apply` 和接管操作通过 Controller 授权，CLI 不直接修改目标。 |
| `internal/publication/` | 跨组件使用的声明、来源引用、快照版本和待确认关联。这里的域名、入口和后端可由 Kubernetes、Git 或文件提供；模型只使用 Go 数据类型。 |
| `internal/source/gatewayapi/` | 只读监听 HTTPRoute、Gateway、GatewayClass 及相关 Namespace，将 Kubernetes 状态翻译成声明。监听器判定和跨 namespace 用例放在本包。 |
| `internal/agent/` | 管理来源实例的同步、快照版本与重传，通过上报客户端发送完整快照。采集接口按 Agent 需要定义，Gateway API 实现可供远程 Agent 和本地采集复用。 |
| `internal/plan/` | 输入已接受快照、有效策略、受管清单及目标观测，输出差异、冲突、来源与步骤依赖。策略匹配、共享记录与删除最后引用的规则均可用内存数据测试。 |
| `internal/controller/` | 认证身份与来源绑定、快照接收、变更触发、按目标协调执行、失败恢复。自动调和、只读预览和手动执行调用同一个计划计算入口。 |
| `internal/publisher/` | 目标对象、观测、获准动作与逐对象结果的接口和类型。只包含各适配器都需要表达的语义，例如对象归属和写入结果未知。 |
| `internal/publisher/{caddy,cloudflare,oxidns}/` | 三个独立 Go 包。各自维护产品配置校验、目标读取、局部写入和验证；Caddy 匹配顺序、Cloudflare 记录 ID、OxiDNS 文件及 reload 协调只在对应包实现。 |
| `internal/store/` | 持久保存 Controller 的快照、受管清单、归属和未完成步骤。Controller 定义其需要的读写操作，由装配入口注入实现。 |
| `internal/config/` | 读取平台配置，解析来源绑定、策略、目标实例与凭据引用；装配时调用对应适配器校验产品专有选项。 |
| `examples/sea/` | 首个可运行的 Sea 策略、Agent 配置和 HTTPRoute 示例。示例使用凭据引用。 |

**依赖方向。** 来源适配器将原生对象转换为 `publication`；`plan` 只使用声明和目标对象等值类型，不读取集群、数据库或网络。`controller` 调用 `plan`，通过接口使用存储与 Publisher。只有装配层需要同时知道具体目标实现。验证这条边界的一条用例是：只给 `plan` 传入两份快照和已有目标观测，就能判定“Sea VIP 变更时 Caddy 要更新，指向同一公网入口的 CNAME 无变化”。

**测试与扩展。** 包测试使用同目录的 `*_test.go`，专用样例放在该包的 `testdata/`。跨 Agent、Controller 和多个目标的组合验收放在 `tests/integration/`。Git、File 和 Traefik 来源落地时再增加 `internal/source/` 下的同级包；共用文件声明解析器随第二个使用方提取。首期不承诺公共 Go SDK，因此无需建立对外的 `pkg/` 或独立 module。

**布局依据。** Go 官方的服务端布局给出了 `cmd/`、`internal/` 和同一 module 内组织命令的做法；Portolan 的单二进制是本项目的部署选择。[Go 官方 module 布局](https://go.dev/doc/modules/layout)

- ExternalDNS 把来源、期望记录、计划、托管元数据和目标适配拆为 `source/`、`endpoint/`、`plan/`、`registry/` 和 `provider/`。Portolan 采用这条采集与计算边界，目标写入按本项目术语命名为 `publisher`。[ExternalDNS 源码目录](https://github.com/kubernetes-sigs/external-dns/tree/ef6272632dd5fad9fcdd006834d7c92933a992d1)
- Envoy Gateway 将 `internal/gatewayapi/`、`internal/ir/` 和 `internal/xds/` 分开。Portolan 在 Gateway API 适配器出口完成转换，避免 Kubernetes 类型进入通用计划模型。[Envoy Gateway 源码目录](https://github.com/envoyproxy/gateway/tree/fe56abb8e351c2f718decc2651886911fedd1ae3/internal)
- Flux Kustomize Controller 分设 `internal/controller/` 与 `internal/inventory/`。Portolan 同样显式保存受管清单，首期由 `store` 持久化，清理决策放在 `plan`。[Flux 源码目录](https://github.com/fluxcd/kustomize-controller/tree/9ed68b7924143d7c3cdcfc1d37950b47eb8649c2/internal)

### 运行时职责

Publisher 汇报、管理员接管和策略合并采用[执行契约与配置示例](../../../../docs/publisher-contract.md)。示例字段拼写留待实现时定稿。

- Agent 在首次缓存同步后按来源生成完整快照。使用持久的来源版本，在同一版本重传时保留相同内容。快照携带已就绪声明与等待中的对象引用；等待对象保留上次关联，成功同步范围中明确退出的对象才解除引用。发布标记和可选策略注解作用于整条路由。
- Controller 将来源身份和父监听器映射到允许的策略。计划以入口实例和域名、或 DNS 实例、视图、区、名称和类型识别目标。每个目标保留来源引用及观测结果。受管对象在外部被删除时保留其管理身份；手工对象首次出现时须显式接管。目标上出现疑似人工替换且归属无法确认时报告冲突。
- 来源、有效策略变更及定期读取目标现状触发同一套差异计算。对同一目标协调排队操作，写入前复核最新期望与模式。显式退役策略应保留目标连接和清理权限直至最后清理完成；删除匹配规则本身不表示退役。已发出的写入若遇模式切换，先记录或读回其结果，再按新模式计算后续动作。
- Caddy Publisher 读回目标监听器的运行配置，按有效匹配顺序核对 SNI、转发地址和端口。可使用不会被前置匹配截断的指定插入点，保留其他路由；发现遮蔽或无法静态确认时暂停。匹配即允许继续依赖的 DNS 步骤。定期比对检查同一组配置字段。
- DNS 记录名来自声明；Controller 根据生效策略逐目标解析记录模式及其值。CNAME 需要一个目标域名，地址模式可引用平台入口 IP 或已就绪的后端 IP。混配或适配器不支持所选类型时拒绝启用该配置。按目标、视图、区和名称检查跨类型冲突后再执行模式切换；部分失败按实际状态恢复。
- Cloudflare 将受管成员绑定到实际区与记录 ID；同名同类型其他成员不随受管成员被改写。首次创建结果未知时，仅发现同值对象及其 ID 不足以证明该次创建，须有能关联创建操作的证据，否则走显式接管。OxiDNS 使用专用规则文件维护地址或别名，校验、热加载并查询对应类型核对实际应答；手工地址和别名沿用显式接管规则。Controller 保存预期操作与结果，写入超时先读回，清理确认成功后才释放受管对象。

### 状态确认与恢复

- **监听器判定。** 为每个域名和 parentRef 分别核对规范化后的父引用、GatewayClass 的 controllerName 及本代 Accepted 条件。显式 sectionName 仍需满足监听器限制。隐式关联只接受一个确定的候选，保留多个独立显式父引用各自的判定结果。监听或重新读取 Namespace 标签、GatewayClass、Gateway 和 Route 状态。以同步且完整的现状区分明确拒绝（如本代 NotAllowedByListeners 与现行规则一致）和暂未确认，分别处理每个旧关联。空名单使用显式空范围，避免底层解释为全局监听。
- **来源移交。** 持久记录具体入口、域名及新旧所有者。移交后旧来源的残留声明不参加冲突裁决或目标引用计数；新所有者退出后不自动回授。
- **共享对象。** 在默认值及策略覆盖解析后比较记录类型、归一化值集合、TTL、代理状态和执行授权。共享写入必须满足各引用的前置条件；自动与手动冲突时暂停该对象。
- **共享文件。** 同一 OxiDNS 实例的规则文件写入、校验和加载共用一个执行队列。恢复时以最新获准执行的对象变更叠加其他对象应保留的受管内容，避免将手动待确认项夹带进整文件写入。候选规则先校验后替换，保存最后可加载版本；明确无效时恢复并确认，响应未知时先读回。文件内容、运行加载状态和逐项应答分别核对。
- **类型迁移。** 在首个删除前按实例、视图、区及名称记录切换意图与已完成步骤；类型之间共享同一执行顺序。恢复前重读该名称的记录并重新计算，只在当前期望验证通过后结束切换。
- **实例迁移。** 稳定 ID 绑定适配器类型与实际设备或账号、区、视图等管理范围。优先使用目标可核对的稳定标识；无法验证变更后的连接仍指向原范围时停止使用该连接。保留原绑定及清理清单；新 ID 不继承旧清单或接管授权。启用配置前做反向重叠检查，将连接别名解析到实际设备与写入范围，检查在用及待清理的绑定；相同 OxiDNS 加载实例暂限一个写入者，Cloudflare 按实际区和管理范围判定。

## Risks / Trade-offs

- 漂移检测有延迟。周期检查与来源上报独立，避免要求应用为外部修改制造新事件。
- Caddy 模块、生效配置的读写接口及 OxiDNS 的写入和热加载权限须在适配时核实。仓库中的模拟验收只证明控制流程，设备能力和生产链路以实际环境验证为准。
