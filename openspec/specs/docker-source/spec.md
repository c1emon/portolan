# docker-source Specification

## Purpose

让独立 Docker 环境通过容器标签声明服务域名，复用平台授权和稳定入口。在容器重建、发现中断以及多服务共用域名时，持续保留有效发布并支持可控撤销。

## Requirements

### Requirement: 独立来源只读发现

Docker Agent SHALL 使用独立来源、凭据和数据库，启动时及默认每 60 秒按 pollSeconds 全量读取所有容器（含停止实例），事件只触发重新扫描。事件流中断须重连并补扫。只读访问受限代理，诊断不得输出凭据、原始标签集合或响应正文。

#### Scenario: 漏事件及代理失联

- **WHEN** 事件流断开且期间发生重建
- **THEN** 周期扫描仍可发现变化，恢复后补扫，重复事件不产生额外版本。列表读取失败、截断或不完整时保留上次状态并报告失败。

#### Scenario: 多环境隔离

- **WHEN** 两个 Docker 环境存在同名 Compose 服务，另有 File Agent 提供后端
- **THEN** 每个实例只运行一个 Provider，使用各自的来源和状态库，拒绝复用其他来源数据库，来源间争用由 Controller 处理。

### Requirement: 单一 Engine 身份保护

Agent SHALL 将首次完整扫描确认的 Engine ID 与来源持久绑定。每轮列表前后身份必须一致且匹配绑定。身份缺失、变化或不可验证时暂停上报和缺失累计，不能自动重绑。

#### Scenario: 代理指向了另一台主机

- **WHEN** 重启或重连后代理返回另一 Engine 的完整空列表，或同轮前后 ID 不同
- **THEN** 保留旧状态并告警，即使超过宽限期也不撤销。原 ID 恢复后完整复查且不补计中断时间。替换 Engine 需新来源及受控移交。

### Requirement: 显式选择声明方式

Agent SHALL 只从 portolan.enable=true 的服务新增声明。portolan.hostnames 与 portolan.routers 是互斥的非空逗号列表。前者独立于 Traefik，后者限制自动发现范围。portolan.backend 和 portolan.policy 仅传递逻辑引用，省略由平台绑定决定。

#### Scenario: 独立发布

- **WHEN** 启用的服务显式声明多个合法具体域名且没有 Traefik
- **THEN** 去除分隔空白、规范为小写并去重，对每个域名单独声明，不读取应用地址或端口作为后端。

#### Scenario: 局部错误

- **WHEN** 同时指定两种列表、列表包含空项或非法名称、启用值无效或指定 Router 缺失
- **THEN** 报告该服务错误，保留该服务最后有效集合，首次无有效值则不新增，其他服务正常调和。

### Requirement: 受限的 Traefik HTTP 发现

Agent SHALL 在开启 Traefik 发现且 traefik.enable=true 时，选择显式 EntryPoint 与非空白名单有交集的 HTTP Router。requireTLS 默认 false，启用时要求显式 tls=true。指定 Router 必须全部符合筛选。仅接受完整可解析且每个可成立分支都具有有限具体 Host 约束的规则。

#### Scenario: 自动与显式选择

- **WHEN** 仅添加 portolan.enable=true，存在 public 与 private 两个 Router，白名单只有 public
- **THEN** 仅发现 public 上的域名。显式选择 private 不能绕过限制，开启 requireTLS 后缺少显式 TLS 的 Router 也不合格。没有合格 Router 时保留原声明并告警。

#### Scenario: 确定域名集合

- **WHEN** 规则为 `(Host("a.example.com") || Host("b.example.com")) && PathPrefix("/api")`
- **THEN** 提取两个域名，反引号字符串等价。Host 约束相交时只保留交集。

#### Scenario: 不完整或不确定规则

- **WHEN** 任一选中规则含 HostRegexp、通配、否定、未知匹配器、无 Host 的或分支、空结果或语法错误
- **THEN** 不提交该服务的部分结果，保留旧值并提示使用显式域名。

### Requirement: 稳定身份与副本一致性

Agent SHALL 在来源内按 portolan.id、Compose project 与 service 二元组、独立容器名称的优先级识别服务。相同服务的副本只产生一组声明，容器 ID、健康状态、IP 和副本序号不参与发布身份。

#### Scenario: 滚动升级

- **WHEN** 新旧副本同时存在且域名、后端、策略或启用状态不同
- **THEN** 冻结该服务上次有效集合并告警，一致后整体更新。停止、重启、健康异常或重建期间若始终观察到相同就绪集合，则不撤销也不改变版本。

#### Scenario: 重建中观察到短暂空档

- **WHEN** 唯一副本重建时完整扫描曾确认缺失，宽限期内同声明恢复
- **THEN** 同一引用从 Ready 转为 Waiting 再回到 Ready，两次转换各推进版本，期间重复等待不推进版本，不触发撤回。

#### Scenario: 非预期身份重复

- **WHEN** 不同 Compose 服务或多个独立容器同时使用相同显式 ID
- **THEN** 报告身份冲突且不任选一个覆盖旧声明，保留可关联的原状态。

#### Scenario: 修改稳定身份

- **WHEN** 同一应用改用新 ID，旧身份处于 retain，新身份对同域名提出不同后端
- **THEN** 旧身份保持独立，提示冲突双方及处理原因。按原身份明确禁用后才能解除该冲突，不根据容器名猜测移交。

### Requirement: 共享域名合并

Agent SHALL 按来源内具体域名合并后端和策略引用均相同的有效声明，保留每个服务的贡献关系。省略引用仅与同样省略相等。不同引用冲突时冻结该域名最后有效发布并告警，首次冲突不得新增。

#### Scenario: 路径分流

- **WHEN** 前端和 API 以不同路径声明相同域名及相同引用，随后其中一个明确禁用
- **THEN** 始终只有一个稳定的发布引用，剩余贡献不受影响。

#### Scenario: 冲突解除

- **WHEN** 两个服务对同一域名指定不同策略或后端，随后恢复一致
- **THEN** 冲突期间其他域名继续更新，解除后按一致结果重新调和。

### Requirement: 主动撤销与保留

Agent SHALL 在同一稳定身份的所有现存副本明确 portolan.enable=false 时立即移除该服务贡献。缺失标签的未管理服务忽略，已管理服务缺失标签保留并告警。有效声明整体变更按新集合更新。

#### Scenario: 删除标签后明确禁用

- **WHEN** 同身份容器重建时丢失启用标签，超过 24 小时后明确设为 false
- **THEN** 缺标期间不按消失计时，明确禁用后无需等待宽限期，最后贡献退出才从快照撤回。

### Requirement: 消失宽限与恢复

Agent SHALL 仅在完整扫描确认全部副本消失时进入待撤销。grace 模式默认累计 24 小时有效缺失时间，可配置正时长。retain 模式持续保留。重新出现取消消失计时，故障、停机和无法确认的间隔不计时。到期仍须成功复查缺失。

#### Scenario: 中断与重启

- **WHEN** 已累计 20 小时，代理不可用 8 小时且 Agent 重启
- **THEN** 恢复首次扫描仍缺失时保持 20 小时，继续确认至少 4 小时后才能撤销最后贡献。提前恢复则清零。

#### Scenario: 永久保留

- **WHEN** retain 下服务消失超过一天
- **THEN** 保留并报告待处理身份，同身份重新出现且明确禁用时仍能撤销。

### Requirement: 可恢复的完整快照

Agent SHALL 持久保存服务有效状态、共享域名结果及撤销进度。上报 Format 3 完整快照，Ready 仅含当前就绪声明，Waiting 仅含待确认关联，同一引用不得同时出现。空集合显式传 []，Backends 始终为 []。状态不可读或无法可靠保存时禁止发送推断的撤销。区分尝试、回执未知和确认成功。

#### Scenario: 回执丢失

- **WHEN** 空集合撤回已发出但回执丢失，重启后业务状态不变
- **THEN** 同版本同内容重放，三个数组均为 []，不能用未成功扫描的空列表替代。

#### Scenario: 跨来源授权

- **WHEN** Docker 声明引用 File 定义的入口，部分域名超过 allowedDomains
- **THEN** Controller 隔离越权项，合法项按获准后端和策略发布。仅 File 更新入口时即可重算，Docker 无需改变版本。

### Requirement: 等待关联隔离就绪操作

Agent SHALL 从首次就绪起固定非空 Parent 和稳定的 Object、Host。缺标、解析失败、副本异常、消失保留或引用冲突导致域名无法确认时，仅以原引用上报 Waiting。无历史上报且尚未就绪时只报告诊断。等待不得授权新发布、接管或移交到该关联。恢复就绪须重新检查平台授权。

#### Scenario: 已有声明进入宽限期

- **WHEN** File 持有域名，Docker 作为候选来源的服务全部消失，Controller 收到等待快照，随后尝试将该名称移交至 Docker
- **THEN** 已有受管配置保留，拒绝以等待关联作为移交目的。恢复后同引用回到 Ready，到期退出则移除 Waiting，File 归属不受影响。

#### Scenario: 首次被拒后转为等待

- **WHEN** 首次 Ready 越权被拒，随后解析失败上报 Waiting，平台再放宽授权
- **THEN** 不创建归属或目标，等待重放也不能激活；仅重新就绪并通过授权后才可发布。

#### Scenario: 共享名称仍有就绪贡献

- **WHEN** 一个服务缺标，另一服务仍以相同引用明确声明同一域名
- **THEN** 该名称保持 Ready，最后一个有效贡献也进入等待时才切换为 Waiting，引用不一致时即刻按冲突处理。

### Requirement: 候选配置隔离

Agent SHALL 隔离候选观察与生效状态，串行持久化同一代次的生命周期结果、快照和尝试版本后才发送。未决交接可恢复，旧循环不能覆盖可能已经生效的候选。

#### Scenario: 候选取消或明确拒绝

- **WHEN** 候选发送前被替换或上报明确未被接受
- **THEN** 原状态继续有效，候选不得改变原贡献或宽限进度；已分配版本不得用于不同内容。

#### Scenario: 候选回执未知

- **WHEN** 候选发出后断线或交接决策落盘前进程中断
- **THEN** 恢复按可能已发送处理，以候选基线继续，迟到的旧结果不得提交；内容不变沿用版本，变化使用更高版本。
