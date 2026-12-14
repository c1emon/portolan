# 从 Nacos 发布 File YAML

将 [services.yaml](../file/services.yaml) 的完整内容原样发布到一个 Nacos 配置项。使用 Nacos 3.x Client API 和内置用户名密码鉴权，已实测的版本及响应见[内网验收记录](../../docs/nacos-acceptance.md)。

1. 在 [agent.json](agent.json) 中填写 Nacos 的服务地址（含部署上下文路径）、命名空间 ID、组名和 Data ID。为读取账号授予该配置所需的只读权限，向 Agent 进程注入 `usernameRef` 和 `passwordRef` 指定的两个环境变量。登录及配置读取共用 15 秒请求超时，远端连接使用受信 HTTPS。
2. 为该 Agent 设置独立的来源 ID、持久数据库路径及 Controller 凭据。在 Controller 的 `sourceCredentials` 增加 `"infra-nacos":"PORTOLAN_NACOS_SOURCE_TOKEN"`，将该变量注入两个进程。参考 [Controller 配置](../file/controller.json)，给新来源添加入口绑定，按需指定可用后端及策略。为由 Nacos 定义的后端在 `platform.backendSources` 指定相应来源。测试时使用独立的后端和域名。默认目标为 Caddy 与 Cloudflare，需要内网解析时参考 [File 的可选 RFC 2136 组合](../file/README.md)。
3. 从仓库根目录运行 `go build ./cmd/portolan` 和 `./portolan agent examples/nacos/agent.json`。首次读取立即进行，之后按 `pollSeconds` 重读（默认 10 秒）。每次读取成功均重新校验；同义文档重报沿用原版本。令牌过期或服务明确拒绝鉴权后，下一轮重新登录。配置删除、请求超时和服务端 5xx 时，下一轮继续使用有效令牌。

登录和配置读取的 JSON 响应体上限分别为 64 KiB 和 8 MiB，包含外层 JSON 及元数据。响应超限、含重复字段、含非法 UTF-8 字节或正文含未配对的 Unicode 代理转义时，Agent 记录读取失败，保留上次快照。

每个有效文档都是完整快照。仅提供非空 `backends` 会撤回该来源之前的域名声明，仅提供非空 `publications` 会撤回其后端定义。同时显式写出 `backends: []` 和 `publications: []` 会撤回两类对象。删除配置项、发布空字符串或任一条目无效时，本轮不上报，Controller 保留上次状态。

已有 File 来源迁移时，先核对后端定义权、两个来源的入口绑定及目标计划。对已有域名使用项目的显式归属移交流程，命令形如 `portolan transfer edge/wiki.example.com infra-file infra-nacos`。后端定义权由 Controller 的 `backendSources` 单独配置。执行前后用 `portolan plan` 和目标实际状态核对变更。[File 归属移交示例](../file/README.md)

## 判读日志

每行带有完成时间、来源、配置坐标和本次轮次。以下为部分字段示例。版本 0 表示未知。轮次在进程重启后重新计数，快照和已持久化的确认版本从数据库恢复。

| 部分字段 | 含义 |
| --- | --- |
| `round=1 stage=read result=failed valid_config=false confirmed_version=0` | 首次登录或读取失败。查看同一行的 `reason`，Agent 在下一轮重试。 |
| `stage=validate result=failed confirmed_version=7` | 已取得内容，YAML 校验失败。原因包含文档或条目位置。 |
| `stage=read result=superseded attempted_version=0` | 配置热重载中断了正在进行的登录或配置读取，该轮没有提交快照。 |
| `stage=report result=superseded attempted_version=0` | 配置热重载替换了采集器，该轮已校验的快照尚未提交，最近确认版本保持原值。 |
| `stage=report result=not_accepted attempted_version=8 confirmed_version=7` | 本地准备失败或 Controller 明确拒绝；具体原因见 `reason`。 |
| `stage=report result=receipt_unknown attempted_version=8 confirmed_version=7` | v8 可能已经到达 Controller，同义重报继续使用 v8。 |
| `round=1 stage=report result=confirmed latest_round=2 latest_stage=read latest_result=failed confirmed_version=8` | 第 1 轮的回执晚到。最新一轮读取仍然失败，`latest_reason` 保留其原因。 |
| `result=confirmation_persistence_failed confirmed_version=8` | 进程已收到 v8 的 204，本地确认记录写入失败。重启可能只能恢复旧确认，后续轮询继续重报。 |

204 表示 Controller 已接收完整快照。逐项授权、归属、计划执行和实际发布结果从 Controller 与目标端核对。

## 客户端选择

官方 Go SDK 提供配置监听、故障转移文件及本地快照。在 `getConfigInner` 中，本地故障转移内容可直接作为成功结果返回，关闭快照回退也不会关闭这条路径。Portolan 每轮需要明确知道远端配置是否可读，因此直接使用官方 v3 Client HTTP API，复用项目现有的 HTTP 客户端与 File YAML 解码器。[SDK 读取实现](https://github.com/nacos-group/nacos-sdk-go/blob/master/clients/config_client/config_client.go) · [Nacos Client API](https://www.nacos.io/en/docs/latest/manual/user/open-api/)

### 跨来源别名

使用 [controller-alias.json](controller-alias.json)，由 [File](../file/services.yaml) 发布 wiki.example.com。将 [aliases.yaml](aliases.yaml) 作为 Nacos 示例配置项的完整内容。docs 只写 DNS，help 等待 wiki 后端与公网发布，guide 另需 docker-traefik 引用权。先核实 wiki 的 edge 路由和公网 DNS，再核实 guide 的独立 SNI 指向 192.0.2.25:8443，最后发布 guide 的 CNAME 到 wiki.example.com。下游需接受 guide 的 Host 和证书。见 [授权与回退](../../docs/publisher-contract.md#来源指定-cname)。
