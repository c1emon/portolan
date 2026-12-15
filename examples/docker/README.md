# 独立 Docker Agent

同一镜像运行两个 Agent，各自使用独立来源、凭据和数据库。Controller 单独部署，负责域名、后端和策略授权。

| 来源 | 声明内容 | 采集方式 |
| --- | --- | --- |
| [one-docker](agent.json) | 业务容器标签中的域名及可选逻辑引用 | 启动、容器事件和每 60 秒全量扫描，默认消失宽限 24 小时 |
| [one-file](file.json) | [services/services.yaml](services/services.yaml) 中的稳定入口 `docker-one`，也可添加静态域名 | 启动即读，示例每 5 秒轮询一次，程序默认 10 秒 |

Docker 端点为隔离网络内无凭据的 `tcp://主机:端口`。Traefik 发现默认关闭，示例只允许 `public`，`requireTLS` 默认 false。

代理固定单一 Engine，需支持 API v1.44，只放行 GET /v1.44/info、/v1.44/containers/json?all=1、/v1.44/events（容器事件）。禁止过滤列表及多机负载均衡。每轮在列表前后校验 Engine ID。仅换地址且 ID 相同时可沿用原库。ID 异常时检查代理并恢复原上游，不能删除库重绑。更换 Engine 需新来源、新库和凭据，确认新绑定与声明后逐项移交，核查旧来源独占名称再退役。无法保证列表完整时选 retain，客户端无法识别语法完整的过滤结果或克隆 ID。

## 声明

只有 `portolan.enable=true` 才新增服务。独立声明可用 `portolan.hostnames=app.example.com,api.app.example.com`，无需 Traefik。可选 `portolan.backend=docker-one` 和 `portolan.policy=sea-edge` 仅传逻辑名称，省略时由绑定决定。

自动发现还需 `traefik.enable=true`，HTTP Router 必须显式列出允许的 EntryPoint，requireTLS 开启时还需显式 tls=true。可用 `portolan.routers=web,api` 限定，所有指定项都要合格，不可同时设置 hostnames。只接受单参数 Host、Path、PathPrefix，双引号或反引号，括号最多 32 层，规则最多 8192 字节。支持如 `(Host("a.app.example.com") || Host("b.app.example.com")) && PathPrefix("/api")`。拒绝 HostRegexp、通配符、否定、未知匹配器、矛盾约束和 `Host("app.example.com") || Path("/")`。这些情况请显式列出域名。路径分流和实际可达性由 Traefik 负责。

服务按 portolan.id、Compose 项目与服务、独立容器名依次识别。副本不一致、缺标或解析失败时修正原身份的所有副本。消失时查看日志中的身份、模式和累计时间，grace 仅累加连续成功扫描之间至多一个轮询周期，失败、重启和重载间隔不计。retain 永久保留，切回 grace 从零开始。需要立即退出时，按原身份恢复并将所有副本设为 `portolan.enable=false`，删除标签不会撤回。

## 上线和回退

如需同时监听本机和内网，在 [controller.json](controller.json) 顶层替换 `listen` 并补齐证书和私钥。下面的示例地址需换成本机实际地址。两个入口都使用 HTTPS，证书需覆盖客户端使用的名称或 IP。修改监听集合后重启 Controller，回退旧版前恢复单字符串并同步调整客户端。Caddy 连接内的 `listen` 保持字符串。详见[监听规则](../../docs/configuration.md#controller-listeners)。

```json
{
  "listen": ["127.0.0.1:9443", "192.0.2.10:9443"],
  "cert": "/etc/portolan/server.crt",
  "key": "/etc/portolan/server.key"
}
```

1. 按 [controller.json](controller.json) 配置授权和实际发布目标。示例 Controller 监听本机回环，需自行提供 HTTPS 反向代理或配置 Controller TLS 并调整两个 Agent 地址。替换示例凭据引用对应的环境变量、地址和目标标识。将 [services/services.yaml](services/services.yaml) 的 `docker-one` 指向 Caddy 可达的反向代理入口。
2. 在本目录设置 PORTOLAN_IMAGE、PORTOLAN_FILE_TOKEN、PORTOLAN_DOCKER_TOKEN，先执行 `docker compose up -d file-agent`，确认入口可用，再执行 `docker compose up -d docker-agent`。两个 Agent 使用同一镜像，各自的数据库卷不能混用。代理独占 Docker socket，挂载只读仍需 HAProxy 的 GET 路径限制。不要对外暴露 2375 或把业务容器接入 discovery 网络。
3. 在业务 Compose 服务添加下列标签。示例中 Caddy 透传 TLS，需在 Traefik 的 `public` 入口为该域名配置有效证书。`requireTLS` 只控制发现时的标签筛选。无需给 Portolan 配置业务容器 IP 或端口。

```yaml
labels:
  portolan.enable: "true"
  traefik.enable: "true"
  traefik.http.routers.web.entrypoints: public
  traefik.http.routers.web.tls: "true"
  traefik.http.routers.web.rule: 'Host("app.example.com")'
```

4. 管理终端设置 `PORTOLAN_URL` 和 `PORTOLAN_ADMIN_TOKEN`，用 `portolan status sources`、`portolan plan` 和实际入口验证授权及发布。204 只确认快照已接收。全量发现失败时 Controller 沿用上次快照，移交前须确认目的来源最近同步成功且 Ready。原有静态名称用 `portolan transfer edge/app.example.com one-file one-docker` 逐项移交，再移除对应静态声明，保留 File 后端。
5. 回退时恢复获准的 File 声明，确认就绪后反向执行 `portolan transfer edge/app.example.com one-docker one-file`。要直接下线则明确禁用并验证目标已清理，再停 Agent。单独停机不会撤回，保留数据卷。

## 更新业务条目

日常只编辑宿主机的 `services/services.yaml`。例如，要修改入口地址并新增一个由 File 管理的静态域名，可将示例更新为下列完整文档。请替换示例地址，并保留现有的其他条目。

```yaml
backends:
  - name: docker-one
    addresses: [192.0.2.26]
    port: 8443
publications:
  - hostname: wiki.app.example.com
    backend: docker-one
```

1. 在 `services/` 中写好临时文件，确认容器用户（UID 65532）能读取，再用 `mv services/services.yaml.new services/services.yaml` 原子替换。保持挂载目录不变。[Compose](compose.yaml) 将其只读挂载到 `/config/services`，File Agent 只轮询 `/config/services/services.yaml`。
2. 无需改动 `file.json`、`agent.json` 或重启容器。下一轮读取成功后，Controller 重新计算引用 `docker-one` 的发布。只改 File 后端时，`one-docker` 的版本可以保持不变。示例公网 DNS 使用固定 CNAME，后端 IP 变化会更新 Caddy 上游。
3. 查看 `docker compose logs --tail 20 file-agent`、`portolan status sources` 和 `portolan plan`。文档无效或文件暂时缺失时，Agent 报错重试并保留上次上报结果。合法文档会整体替换旧快照，漏写的条目将从该来源撤回。清空全部条目须同时写明 `backends: []` 和 `publications: []`。

**从旧版单文件挂载迁移**时，先将原有完整业务文件复制到新目录，核对内容后再更新 `file.json` 和 `compose.yaml`。保留原来源、凭据和数据卷，执行一次 `docker compose up -d --force-recreate file-agent` 使挂载生效。后续增改条目无需重建。

## 改名

例如从 Compose 身份迁到 `portolan.id=web`，先让新旧身份并行声明相同域名和引用，确认新贡献后用旧身份明确禁用全部旧副本，确认退出再改新引用。无法并行时安排窗口先禁用再启用。retain 下旧身份若已消失，按原身份临时恢复并禁用，避免旧贡献与新后端冲突。迁移域名时先声明 `portolan.hostnames=app.example.com,new.app.example.com`，确认新名发布成功后再移除旧名。直接替换可能导致旧名撤回而新名被拒。

实机联测和目录挂载验证的范围见 [Docker 与 File 验收记录](../../docs/docker-acceptance.md)。
