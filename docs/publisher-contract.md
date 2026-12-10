# Publisher 执行、接管与目标配置

本文描述 Sea 首期的操作约定。YAML 字段、注解前缀及 CLI 拼写为提议形式；验收以可观察行为为准。

## 执行结果与恢复

Controller 为每个目标对象保存其来源、期望值、最近观测、当前动作及执行结果。Publisher 只使用该目标的凭据，按对象回报已完成的步骤、当前可确认的生效状态和失败原因。批量写入部分成功时分别报告；日志和计划仅展示配置差异与凭据引用。Controller 在每次恢复操作前重新检查声明、管理归属、执行模式和当前期望。

| Publisher 可确认的结果 | Controller 的后续行为 |
| --- | --- |
| 只读观测失败 | 显示现状未知及上次观测时间；等待重新读取，保留受管清单。 |
| 目标明确拒绝写入 | 记录未写入及原因。配置或权限错误等待修正，可恢复的临时错误按策略重试。 |
| 请求已发出，响应中断 | 标记写入结果未知，先读回。已生效则补记成功；仍有差异且授权有效才执行剩余动作。 |
| 配置已写入，加载或验证未完成 | 保留已完成步骤和待验证原因，依赖此结果的步骤继续等待。重新观测后只补尚未完成的步骤。 |
| 核对生效状态成功 | 完成该对象的动作并放行依赖步骤。删除时须确认受管条目已移除，才释放清单中的归属。 |
| 同名对象未接管，或无法确认归属 | 列出冲突对象，暂停该项写入；独立对象继续处理。 |

**OxiDNS 示例。** 专用文件已替换但 reload 失败时，报告“文件已写入，运行配置待确认”。恢复时核对专用文件、加载状态与实际 DNS 应答：文件符合当前期望且仍需加载时，只重试加载并回读；已经成功加载且应答相符时直接确认。配置校验失败则报告错误，等待修正。删除只要求受管规则移除并已加载；若撤销后由其他合法解析路径提供应答，不能仅凭域名仍可解析就删除其他记录。

## 接管一条已有规则

1. 管理员通过只读计划查看具体目标实例、对象（SNI 或 DNS 区、视图、名称及记录类型）、来源、现值和期望值。无人处理时保留现状。
2. 拟用 `portolan adopt <冲突项ID>` 授权接管所展示的单个对象。显示接管后可能发生的修改及日后撤销的影响。Controller 核验管理员权限并重新读取目标；对象、现值或期望已变化时，旧确认失效，展示新差异。来源上报凭据没有接管权限。
3. 普通目标在现值符合期望时仅登记归属；需要改写时遵循当前自动或手动策略。接管已有目标与移交两个来源之间的声明归属是独立操作。

**OxiDNS 存量迁移。** 日常 Publisher 只写专用规则文件。管理员通过原有手工配置流程移出所选旧条目，同时准备等价的受管条目，一并校验、加载并查询确认；检查同名地址、CNAME 或重写规则是否仍会接管该查询。只有旧规则已移交且受管规则确认生效，才完成归属登记。失败时保留待确认状态和原配置的恢复途径；同名应答恰好相同不能作为迁移完成的依据。

## 配置由谁决定

Controller 按来源身份与监听器选择唯一的默认策略，或接受路由显式引用的获准策略。对每个目标，先取实例默认值，再应用所选策略的显式覆盖。未填写字段继承，显式 `false` 也是覆盖。DNS 记录模式和取值来源作为一组整体覆盖，切换模式时同时提供新取值来源。TTL 和 Cloudflare 代理状态分别继承或覆盖。Controller 在生成目标动作前校验合并结果，包括类型支持及参数组合；无效配置沿用最后有效版本。

以下节选展示同一 Cloudflare 实例上的一个策略覆盖。凭据由执行端解析引用；示例中的域名和标识用于说明。

```yaml
targets:
  cf-main:
    type: cloudflare
    zone: example.com
    credentialRef: cf-main-api
    defaults:
      record: {mode: cname, target: edge.example.net}
      ttl: auto
      proxied: true
policies:
  edge-direct:
    targets:
      cf-main:
        proxied: false
bindings:
  - source: sea
    gateway: gateway/public
    listener: app-https
    defaultPolicy: edge-direct
    allowedPolicies: [edge-direct]
```

对应 HTTPRoute 的节选如下。发布注解作用于整条路由；每个具体域名分别与其父监听器匹配。只填写发布标记时采用匹配的默认策略。

```yaml
metadata:
  annotations:
    portolan.clemon.icu/publish: "true"
    portolan.clemon.icu/policy: edge-direct
spec:
  hostnames: [blog.example.com]
  parentRefs:
    - namespace: gateway
      name: public
      sectionName: app-https
```

假设监听器允许该域名，且该路由已被接受，计划应列出 `cf-main` 上的 `blog.example.com CNAME edge.example.net`，TTL 为自动、代理关闭。应用只引用策略；其他获准策略仍可让同一目标发布 A/AAAA，或组合 Caddy 和 OxiDNS。
