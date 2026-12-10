## MODIFIED Requirements

### Requirement: 采集显式加入管理的路由

Sea Agent SHALL 只读监听指定 namespace 中带发布标记的 HTTPRoute，省略名单时覆盖所有 namespace，显式空列表表示空范围，配置无效则沿用最后有效范围。每个具体域名分别与已接受的父监听器匹配，上报来源、原始对象、Gateway、监听器、逻辑后端引用及可选策略；同一快照中独立上报指定 Gateway 的地址观测。

#### Scenario: 跨 namespace 取得后端

- **WHEN** fxep/tduck 加入管理，关联 gateway/public 的 app-https
- **THEN** Agent 从 Gateway 状态读取地址，为匹配的具体域名生成声明。单独更新 VIP 也触发快照；监听器通配符本身不生成发布。

#### Scenario: 新域名尚无本代接受状态

- **WHEN** 路由域名已更新，但匹配父引用和 GatewayClass 控制器的 Accepted 条件仍属于上一代，或只有其他控制器报告接受
- **THEN** 将受影响关联标为待确认，保留上次生效发布，新域名等待；只有对应控制器的 Accepted 为 True 且 observedGeneration 等于当前路由 generation 时，才继续判定监听器。

#### Scenario: 未指定 sectionName 时判定监听器

- **WHEN** 一个 parentRef 省略 sectionName
- **THEN** 对该父引用和每个具体域名按端口、协议、允许的路由种类及 namespace、监听器域名交集筛选。恰好一个有效监听器时上报其身份供 Controller 匹配策略；多个候选时报告歧义并等待，不按列表顺序或已有发布策略任选其一。

#### Scenario: 来源范围从单个 namespace 缩为零

- **WHEN** 有效名单从 [fxep] 改为 []，Agent 完成新配置同步
- **THEN** 提交该来源路由声明为空的有效快照，保留独立配置的 Gateway 观测，按归属和执行模式撤销旧声明；省略名单则监听全部 namespace。

#### Scenario: 一个父关联明确退出

- **WHEN** 路由有两个已发布父关联，路由显式移除其中一个，或最新同步数据确认该关联被监听器授权规则拒绝
- **THEN** 仅撤销已退出的路由、父关联和域名组合，保留其他有效引用。Namespace 标签、GatewayClass、监听器及路由状态发生变化均触发重算。Gateway 重建、缓存未同步或权限不足时按待确认处理；旧状态不能推翻当前已确认的授权限制。

#### Scenario: 最后一条集群路由退出

- **WHEN** File 引用指定 Gateway，最后一条受管 HTTPRoute 删除并随后发生 VIP 更新
- **THEN** 仅撤销对应路由，Gateway 仍向 File 发布提供最新 VIP。VIP 暂缺时保留 File 已有发布。

## ADDED Requirements

### Requirement: 入口归属与独立后端授权

Controller SHALL 按逻辑入口 ID 和具体域名跟踪归属。每个逻辑后端只有一个获准的地址来源；按来源绑定分别验证引用权和策略。合法地址变更触发所有获准引用方重算，后端端口仅影响入口转发。后端撤回或暂缺时现有依赖发布保留，新发布等待。

#### Scenario: 授权分离

- **WHEN** File 获准引用 Sea 后端，却同时试图改写其地址
- **THEN** 拒绝地址覆盖，合法发布继续按 Sea 观测计算，并报告被拒定义。

#### Scenario: 平滑切换 Sea 归属

- **WHEN** 旧 Sea 入口明确绑定到逻辑入口，随后将同一域名显式移交给 File
- **THEN** 保留旧清单和移交历史；仅改变标识或所有者且期望值相同时无目标写入，旧来源重报不能夺回域名。存在歧义的迁移不生效。

#### Scenario: 后端被撤回

- **WHEN** 地址来源从有效快照中移除后端，其他来源仍声明引用它的域名
- **THEN** 显示依赖待确认，保留已生效配置；后端恢复后按最新地址重算。
