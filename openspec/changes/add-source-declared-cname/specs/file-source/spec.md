# Spec Delta

## ADDED Requirements

### Requirement: 文件中的独立别名声明

File Agent SHALL 允许 publications 条目声明 `cname`，与 `backend` 互斥，可指定 `policy`。仅别名可提供布尔字段 `requireBackend` 和 `inheritRoute`，均默认 false。路由继承要求显式启用后端校验。目标须满足项目具体主机名规则，拒绝空值、IP、通配符及自指。采集阶段不得要求目标在本文件中存在。

#### Scenario: 混合发布

- **WHEN** 同一文件列出引用外部来源后端的服务、指向第三方的普通别名、仅要求后端的别名以及同时开启两个开关的别名
- **THEN** 同一完整快照保留各自的主机名、策略和目标语义。仅有非空别名列表且省略 backends 也有效，后端定义集合为空。

#### Scenario: 非法组合保护整份文件

- **WHEN** 某项同时指定 backend 和 cname、无 cname 却提供任一开关、仅开启 inheritRoute、目标不合法或把布尔值写成字符串
- **THEN** 报告条目位置和原因，整份不上报，保留上次确认的两类对象。

#### Scenario: 语义版本

- **WHEN** 别名将省略的开关改为显式 false，随后改指或改变任一有效开关
- **THEN** 前者沿用版本，后者产生新版本。删除最后一项仍须按既有完整快照规则显式清空。
