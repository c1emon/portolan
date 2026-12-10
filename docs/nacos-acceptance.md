# Nacos 来源接口与链路验收

2026-12-10，在专用 Docker bridge 上运行官方 `nacos/nacos-server:v3.2.4`，镜像摘要为 `sha256:1c191c30c8cd5ff2a72bf576555dbaa57a616378c55168651a74aefadedf7708`。服务以 standalone 模式使用内置数据库，客户端、管理员和控制台鉴权均已启用。端口仅映射到宿主机回环地址。Portolan Agent、Controller 和 Caddy 为独立真实进程，Caddy v2.11.7 加载 caddy-l4 v0.1.3。此记录覆盖这一条本地隔离内网链路及 Caddy 管理面的实际路由结果。共享环境、OxiDNS、Cloudflare 和业务端到端流量在本次范围之外。

## Nacos 3.2.4 实际响应

使用默认 Nacos 鉴权插件。管理账号准备测试配置与权限，Agent 账号仅获 `public:PORTOLAN_ACCEPT:config/services.yaml` 的 `r` 权限。`public` 是这里使用的 namespace ID。登录通过 `POST /nacos/v3/auth/user/login` 提交表单 `username`、`password`，成功时顶层返回 `accessToken` 与以秒为单位的 `tokenTtl`。读取通过 `GET /nacos/v3/client/cs/config` 传递 `namespaceId`、`groupName`、`dataId`，Agent 用 `Authorization: Bearer` 请求头携带令牌。[官方客户端接口](https://www.nacos.io/en/docs/v3.2/manual/user/open-api/) · [默认鉴权插件与资源名](https://www.nacos.io/en/docs/v3.2/plugin/auth-plugin/)

| 操作 | 实测结果 |
| --- | --- |
| 登录密码错误 | HTTP 403，未取得令牌。 |
| 有效账号登录，但读权限尚未授予 | 读取返回 HTTP 403、业务码 10001。授予上述单项读取权限后成功。只读账号尝试从管理接口发布同一项也得到 403/10001。 |
| 读取存在的配置 | HTTP 200、顶层 `code=0`；`data.content` 为原文，`data.success=true`、`resultCode=200`、`errorCode=0`。 |
| 读取已删除项 | HTTP 200、`code=20004`、`data=null`。 |
| 发布空字符串 | 管理发布接口返回 HTTP 400、`code=10000`，再次读取仍是原值。成功响应内的 `content:""` 由 HTTP 测试服务构造，交给 YAML 校验后整份拒绝。 |
| 过期与重新登录 | 默认登录返回 TTL 18000 秒。将测试服务 TTL 改为 6 秒，原令牌过期后实际读取返回 403/10001，重新登录取得的令牌能读到原配置。 |
| 服务失去响应 | 暂停专用 Nacos 容器，Agent 的请求超时，本轮没有上报。恢复容器后原进程重新读到同一文档。HTTP 5xx、异常 JSON 和缺失内容字段另由测试服务覆盖。 |

## 重现链路与结果

1. 在专用实例创建上述账号、角色和坐标。通过管理接口 `POST /nacos/v3/admin/cs/config` 写入专用测试项，以 `DELETE` 删除。给 File 和 Nacos 分别准备独立 Agent 和 Controller 数据库及等价来源绑定。绑定允许本来源定义且引用 `pool`，策略自动发布一个 Caddy SNI 目标。Caddy 的 `edge` layer4 server 配置唯一 `@id`、回环监听器和初始空路由表。Agent 轮询设为 1 秒。
2. File 先读取含一个后端和一个具体域名的双类文档，核对 Controller 接收的 `Ready`、`Waiting`、`Backends` 及 Caddy 路由的 TLS SNI 与上游地址、端口。让 File 提交显式双空列表，确认路由表已清空，再停止这组 Agent 和 Controller。Nacos 使用同一份 YAML 与等价配置，从干净数据库开始。
3. 在 Agent 到 Controller 之间放置回环转发代理，记录上游实际返回的状态和提交版本。在 Controller 到 Caddy 之间统计实际成功的 `PATCH`。直接读取 Caddy `GET /config/apps/layer4/servers/edge` 的管理配置，以路由数量、受管 ID 和上游验证目标结果。统计和比较均在内存进行，凭据和请求正文不写入验收记录。

| 场景 | Agent、Controller 与目标的实测结果 |
| --- | --- |
| 首次发布 | 先撤销读权限。Agent 冷启动为 `read/failed`，无有效配置，确认版本为 0。恢复读权限后，同一进程上报 v1 并获 204。三组对象字段和 Caddy 的 SNI/上游与 File 一致。Controller `/plan` 的引用来源为 Nacos，使用该来源凭据上报其他来源 ID 得到 403。 |
| 断连恢复 | 暂停 Nacos 直到超过 15 秒请求超时，Caddy 保留原路由，Controller 未收到新快照。恢复后同一进程重报 v1。 |
| 单类更新 | v2 只列非空后端，之前的域名被撤回，Caddy 的受管路由消失。重新发布原双类文档成为 v3，路由恢复。 |
| 整批校验和删除 | 同时修改合法后端、追加非法通配域名，连续两轮记录 `validate/failed` 和条目位置，Controller 接收数不变，Caddy 仍保留 v3 上游。删除该项后，连续读取失败，仍无快照提交，最近确认为 v3。 |
| 恢复发布但丢失回执 | 重新创建该项，改用另一个合法上游。代理实际收到 Controller 对 v4 的 204，随后关闭 Agent 一侧连接。Caddy 已更新上游，Agent 显示 `report/receipt_unknown`、尝试 v4、确认 v3。 |
| 重启重放 | 停止 Agent，恢复代理，沿用原 Agent 数据库重启。Controller 再次对 v4 返回 204，重发请求体逐字节相同。Caddy 路由、受管 ID 和上游相同，成功 `PATCH` 增量为 0。删除配置后再次重启 Agent，首次读取失败仍显示确认 v4。 |
| 显式清空 | 发布 `backends: []` 与 `publications: []`，Agent 以 v5 上报，Caddy 路由归零。整个流程含 File 基线的两次操作，Caddy 共接受 7 次 `PATCH`。 |

本地协议回归可通过 `go test ./internal/source/nacos ./cmd/portolan` 重跑。真实链路中的故障代理仅用于观察上报及丢弃回执；配置读取、Controller 版本处理及 Caddy 配置写入均由实际进程执行。
