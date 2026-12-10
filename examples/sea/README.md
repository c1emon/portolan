# Sea 域名发布示例

在仓库根目录运行以下命令。第二条命令读取同目录的策略和 HTTPRoute 示例，使用临时状态库和本地替身走通上报、自动发布、入口漂移修复和撤销。

```sh
go build ./cmd/portolan
go test ./tests/integration -run 'TestSeaLifecycle|TestWatchToPeriodicRepairAndWithdrawal' -count=1
go test ./...
```

示例路由在 `fxep`，通过 `gateway/public` 的 `app-https` 发布 `blog.example.com`。假设后端 VIP 是 `192.0.2.25`，生成的计划如下。

| 目标 | 期望对象 | 执行条件 |
| --- | --- | --- |
| edge | SNI 转发至 `192.0.2.25:443` | 指定监听地址上的生效匹配顺序可确认 |
| public | CNAME 指向 `ingress.example.net` | edge 已验证，TTL 继承为自动（1），策略显式关闭代理 |
| internal | sea 视图中的 A 为 `192.0.2.25`，TTL 60 | 独立执行，IPv6 VIP 生成 AAAA |

## 运行条件

- **Agent** 使用 kubeconfig 或 Pod ServiceAccount。HTTPRoute 在配置的 namespace 中需要 list/watch，Gateway、GatewayClass 和 Namespace 需要集群范围的 list/watch，以处理跨 namespace 父引用。省略 `namespaces` 表示全部，`[]` 表示空范围。读取完整同步数据后，缩小范围会触发撤销。Route 使用 `portolan.clemon.icu/publish: "true"`，可用 `portolan.clemon.icu/policy` 请求绑定允许的策略。
- **Controller** 使用持久目录保存 bbolt 数据库。Agent 持久保存自己的数据库以保留来源版本。配置中的凭据名称引用环境变量。Agent 和 Controller 使用同一个来源 token；管理员 token 单独提供。两台机器之间使用 HTTPS，在 Controller 配置中指定 `cert`、`key` 和监听地址，并在 Agent 上配置信任。
- **Caddy** 需要 caddy-l4 的 TLS SNI matcher、proxy handler 和可读写的管理接口。为示例配置名为 `edge`、监听 `:443` 的 layer4 server，设置设备内唯一的 `@id` 为 `sea-edge-server`，并配置 `routes` 列表。更新使用目标 server 的 ETag。示例的插入位置 0 位于第一条规则之前；省略时追加。请按实际监听器选择位置。
- **Cloudflare** 将示例 zone 名和 zone ID 改为实际绑定。token 应具备该区的读取和 DNS 编辑权限。新增成员用操作标记关联回执，后续更新和撤销按记录 ID 执行。平台地址模式写作 `{"mode":"address","source":"platform","addresses":["192.0.2.10","2001:db8::10"]}`。
- **OxiDNS** 的 Controller 进程须可原子替换专用规则文件，并可访问同一实例的 reload API、reload 状态 API 和该视图的 DNS 查询地址。示例将 `portolan.zone` 交给 OxiDNS `arbitrary` executor，在该视图的 sequence 中先执行，再进行上游转发。首次使用时提供空的专用文件。用独立的手工 TXT 记录配置实例标识 `identity.sea.example.net`，应答为 `sea-resolver-01`；每个实际实例使用唯一标识。`generation.sea.example.net` 留给加载验证，探测查询应直接到目标实例。API 采用 Basic Auth 时，设置连接的 `username` 和保存密码的 `credentialRef`。
- **手工 DNS 规则** 在 `manualZones` 列出相关 zone 文件，在 `manualHosts` 和 `manualAliases` 列出可能覆盖同名查询的 hosts、redirect 规则文件。现有人工地址或别名迁移时，由管理员移出原规则，在专用文件中准备等价的精确记录，更新文件内的代次 TXT，加载并核对后再接管。OxiDNS 1.6.1 的 arbitrary 按名称和请求类型匹配，此示例校验直接 CNAME 查询；客户端查询 A/AAAA 时的别名追踪还取决于该视图的解析链。[OxiDNS arbitrary 实现](https://github.com/svenshi/oxidns/blob/v1.6.1/src/plugin/executor/arbitrary.rs)

准备好环境和目标后，在各自的持久工作目录启动对应角色。示例使用回环地址，在分机部署时替换为实际 HTTPS 地址。

```sh
./portolan controller examples/sea/controller.json
./portolan agent examples/sea/agent.json
```

## 预览、确认与恢复

管理客户端读取 `PORTOLAN_URL` 和 `PORTOLAN_ADMIN_TOKEN`。只读计划返回步骤、当前观测、来源和确认值。手动执行或接管时，将对应步骤的确认值作为参数。来源移交的入口键为 `<gateway namespace>/<gateway>/<listener>/<hostname>`。

```sh
export PORTOLAN_URL=http://127.0.0.1:9080
./portolan plan
./portolan apply "$confirmation"
./portolan adopt "$confirmation"
./portolan transfer gateway/public/app-https/blog.example.com sea new-source
```

将策略的 `mode` 设为 `manual` 可预览差异并逐对象确认。策略明确退役时设置 `retired: true` 并保留目标连接，直至受管清单清空。有效配置会在周期比对时重新读取。写入回执中断后，Controller 重读目标和最新授权。OxiDNS 的 `.last-good` 文件与受管文件位于同一目录，用于恢复最近可加载配置。

## 本地验收使用的组件

组合测试运行真实的 Portolan 采集、informer、认证 HTTP 上报、bbolt、调和循环及 Caddy 适配器。Kubernetes 使用官方 fake client，Caddy 活动配置通过本地 HTTP 替身提供。组合场景中的 DNS 目标为内存替身。分包测试另用 Cloudflare 官方 SDK 连接本地 HTTP 服务，并在临时目录验证 OxiDNS 候选规则、共享 reload、回滚与各类型应答。实际设备模块、账号权限、网络可达性和生产 DNS 解析链需在部署环境核实。
