# Sea 域名发布示例

在仓库根目录运行以下命令。第二条命令读取同目录的策略和 HTTPRoute 示例，使用临时状态库和本地替身走通上报、自动发布、入口漂移修复和撤销。

```sh
go build ./cmd/portolan
go test ./tests/integration -run 'TestExampleAssembly|TestSeaLifecycle|TestWatchToPeriodicRepairAndWithdrawal' -count=1
go test ./...
```

示例路由在 `fxep`，通过 `gateway/public` 的 `app-https` 发布 `blog.example.com`。假设后端 VIP 是 `192.0.2.25`，生成的计划如下。

| 目标 | 期望对象 | 执行条件 |
| --- | --- | --- |
| edge | SNI 转发至 `192.0.2.25:443` | 指定监听地址上的生效匹配顺序可确认 |
| public | CNAME 指向 `ingress.example.net` | edge 已验证，TTL 继承为自动（1），策略显式关闭代理 |
| private-auth（可选） | sea 视图中的 A 为 `192.0.2.25`，TTL 60 | 独立执行，IPv6 VIP 生成 AAAA |

## 运行条件

- **Agent** 必须通过 `gatewayBackends` 将 `sea-gateway` 映射到 `gateway/public`，即使 namespace 范围为空也继续上报该 Gateway 的观测。使用 kubeconfig 或 Pod ServiceAccount。HTTPRoute 在配置的 namespace 中需要 list/watch，Gateway、GatewayClass 和 Namespace 需要集群范围的 list/watch，以处理跨 namespace 父引用。省略 `namespaces` 表示全部，`[]` 表示空范围。读取完整同步数据后，缩小范围会触发撤销。Route 使用 `portolan.clemon.icu/publish: "true"`，可用 `portolan.clemon.icu/policy` 请求绑定允许的策略。
- **Controller** 使用持久目录保存 bbolt 数据库。Agent 持久保存自己的数据库以保留来源版本。配置中的凭据名称引用环境变量。Agent 和 Controller 使用同一个来源 token；管理员 token 单独提供。两台机器之间使用 HTTPS，在 Controller 配置中指定 `cert`、`key` 和监听地址，并在 Agent 上配置信任。
- **Caddy** 需要 caddy-l4 的 TLS SNI matcher、proxy handler 和可读写的管理接口。为示例配置名为 `edge`、监听 `:443` 的 layer4 server，设置设备内唯一的 `@id` 为 `sea-edge-server`，并配置 `routes` 列表。更新使用目标 server 的 ETag。示例的插入位置 0 位于第一条规则之前；省略时追加。请按实际监听器选择位置。
- **Cloudflare** 将示例 zone 名和 zone ID 改为实际绑定。token 应具备该区的读取和 DNS 编辑权限。新增成员用操作标记关联回执，后续更新和撤销按记录 ID 执行。平台地址模式写作 `{"mode":"address","source":"platform","addresses":["192.0.2.10","2001:db8::10"]}`。


默认的 `controller.json` 只需 Caddy 和 Cloudflare。需要内网应答时改用 [controller-private.json](controller-private.json)，为 `private-auth` 准备独立的 `example.com` 内网权威区。将 `server`、`identity` 和 `keyName` 换成实际值，在区内预置对应的 `_portolan-id.example.com` TXT，用 `PORTOLAN_PRIVATE_TSIG` 提供独立密钥。按 [RFC 2136 指南](../rfc2136/README.md) 授权业务记录和标记，注意单独示例的子区无法覆盖这里的域名。

### 仅使用内网目标

`controller-private.json` 同时发布公网和内网记录。仅使用 Caddy 和 RFC 2136 时，在仓库根目录用以下命令预览配置。它同时移除 Cloudflare 目标、策略引用和连接，保留 `gateway/public` 作为 Gateway 名称。

```sh
jq 'del(.platform.targets.public,
        .platform.policies["sea-edge"].targets.public,
        .connections.public)' examples/sea/controller-private.json
```

将输出另存为独立配置，替换示例地址、区域和凭据引用。内网 A/AAAA 指向 Gateway VIP，客户端可直连 Gateway。验证 Caddy 时需另将同一域名解析到 Caddy 入口，分别检查两条路径的证书和后端响应。参见[内网实机验收](../../docs/controller-acceptance.md)。

## 启动

以下命令使用默认的公网示例。仅使用内网目标时，将第一条命令的配置路径换成上一步保存的文件。分别在两个终端启动，确保各自的数据库路径可持久化。分机部署时替换回环地址并配置 HTTPS。

```sh
./portolan controller examples/sea/controller.json
./portolan agent examples/sea/agent.json
```

## 预览、确认与恢复

管理客户端读取 `PORTOLAN_URL` 和 `PORTOLAN_ADMIN_TOKEN`。只读计划返回步骤、当前观测、来源和确认值。手动执行或接管时，将对应步骤的确认值作为参数。来源移交的入口键为 `<entrance>/<hostname>`。

```sh
export PORTOLAN_URL=http://127.0.0.1:9080
./portolan status
./portolan status failures
./portolan plan
./portolan apply "$confirmation"
./portolan adopt "$confirmation"
./portolan transfer edge/blog.example.com sea new-source
```

`status` 只读取控制器已有状态，`plan` 会重新观测目标。排障时先查看 [故障分类和恢复方式](../../docs/publisher-contract.md#故障处理)。将策略的 `mode` 设为 `manual` 可预览差异并逐对象确认。策略明确退役时设置 `retired: true` 并保留目标连接，直至受管清单清空。有效配置会在周期比对时重新读取。写入回执中断后，Controller 重读目标和最新授权。

Controller 启动时，暂时无法核验身份的目标会等待重试。为避免多个实例写入同一设备，同类 Publisher 在此期间暂停；其他类型的独立目标仍可调和，依赖未验证入口的步骤继续等待。目标连接和管理范围不变时，Controller 可以在等待期间接受策略切换和来源凭据变更。已确认的物理范围冲突会使候选配置校验失败。

## 本地验收使用的组件

组合测试运行真实的 Portolan 采集、informer、认证 HTTP 上报、bbolt、调和循环及 Caddy 适配器。Kubernetes 使用官方 fake client，Caddy 活动配置通过本地 HTTP 替身提供。组合场景中的 DNS 目标为内存替身。分包测试另用 Cloudflare 官方 SDK 连接本地 HTTP 服务。实际设备模块、账号权限、网络可达性和生产 DNS 解析链需在部署环境核实。

活动策略必须提供非空的 `targets`，省略、null 或 {} 都会拒绝整份配置。部分移除时保留其余目标，例如 `{"mode":"manual","targets":{"edge":{}}}`。整项退役可用 `{"mode":"manual","retired":true}`，保留绑定和连接，逐项核对并确认清理。
