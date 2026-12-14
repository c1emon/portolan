# file-source Specification

## Purpose
使平台可以从一个可原子替换的本地声明文件取得独立的后端定义和具体域名发布。通过完整快照、显式清空与来源授权，使文件缺失、挂载中断和误编辑期间的已发布服务得以保留。

## Requirements

### Requirement: 文件采集与显式清空

File Agent SHALL 在启动及周期重读时解析单个 YAML 文档；允许 backends 和 publications 独立存在。完全清空须同时提供两个空列表。未知或重复字段、重复后端名或域名、无效地址或端口、通配或正则 hostname 均使整份采集失败。处理失败 SHALL 保留最后确认快照并报告位置和原因。

#### Scenario: 空内容和有效清空

- **WHEN** 文件缺失、为空、为 {}、只有一个空列表或将 publications 拼错
- **THEN** 两类对象均保留；文件恢复并明确给出两个空列表后，按来源归属撤回两类对象。

#### Scenario: 两类对象独立

- **WHEN** 有效文件只列若干后端，或只列若干发布
- **THEN** 缺省集合为空；清空域名且保留后端时，其他获准来源仍可引用这些地址。

#### Scenario: 批内有误

- **WHEN** 同一文件含合法地址更新和一条重复或通配的 hostname
- **THEN** 指出错误条目，两类更新均不提交。

### Requirement: 独立身份与幂等上报

File Agent SHALL 使用来源专属身份、版本及持久化状态提交两类对象的完整快照。语义不变的重读和重传沿用原版本；恢复过往内容但与当前内容不同须递增版本。

#### Scenario: 重启和重传

- **WHEN** Controller 已收到上报但回执丢失，Agent 重启且文件仍相同
- **THEN** 以原版本和内容重报，目标无重复变更。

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
