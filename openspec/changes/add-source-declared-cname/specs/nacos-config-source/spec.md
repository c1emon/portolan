# Spec Delta

## ADDED Requirements

### Requirement: Nacos 别名与 File 语义一致

Nacos Agent SHALL 采用与 File 完全相同的别名字段、组合校验、默认值、规范化和完整快照规则，以自身身份上报。目标服务或后端可以由其他来源持有，无需将其定义复制到 Nacos。

#### Scenario: 跨来源更新

- **WHEN** Nacos 仅发布别名，依次新增外部 CNAME、改指 File 持有的服务并开启后端校验、按授权启用路由继承
- **THEN** 每次有效变更均可追溯到 Nacos 自身的新版本，Controller 在等价授权下得到与 File 相同的计划。目标持有者和后端定义权保持不变。

#### Scenario: 误删配置与主动撤回

- **WHEN** 配置项被删除、读取失败或任一别名非法
- **THEN** 不提交部分结果或空快照，最近确认版本及既有发布保留。
- **WHEN** 配置恢复并提交有效完整快照，明确移除该别名
- **THEN** 仅按该来源已退出的声明生成撤回计划。其他来源的服务与后端不受影响。
