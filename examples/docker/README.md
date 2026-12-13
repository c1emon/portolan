# 独立 Docker Agent

见 [agent.json](agent.json)。每个 Agent 使用独立来源、凭据、数据库及单一 Provider。
端点为隔离网络内无凭据的 tcp://主机:端口。默认每 60 秒扫描，grace 默认 24h。
Traefik 发现默认关闭，开启需列出允许的 EntryPoint，requireTLS 默认 false。

代理固定单一 Engine，需支持 API v1.44，只放行 GET /v1.44/info、/v1.44/containers/json?all=1、/v1.44/events（容器事件）。禁止过滤列表及多机负载均衡。每轮在列表前后校验 Engine ID。仅换地址且 ID 相同时可沿用原库。ID 异常时检查代理并恢复原上游，不能删除库重绑。更换 Engine 需新来源、新库和凭据，确认新绑定与声明后逐项移交，核查旧来源独占名称再退役。无法保证列表完整时选 retain，客户端无法识别语法完整的过滤结果或克隆 ID。

## 声明

只有 `portolan.enable=true` 才新增服务。独立声明可用 `portolan.hostnames=app.example.com,api.app.example.com`，无需 Traefik。可选 `portolan.backend=docker-one` 和 `portolan.policy=sea-edge` 仅传逻辑名称，省略时由绑定决定。

自动发现还需 `traefik.enable=true`，HTTP Router 必须显式列出允许的 EntryPoint，requireTLS 开启时还需显式 tls=true。可用 `portolan.routers=web,api` 限定，所有指定项都要合格，不可同时设置 hostnames。只接受单参数 Host、Path、PathPrefix，双引号或反引号，括号最多 32 层，规则最多 8192 字节。支持如 `(Host("a.app.example.com") || Host("b.app.example.com")) && PathPrefix("/api")`。拒绝 HostRegexp、通配符、否定、未知匹配器、矛盾约束和 `Host("app.example.com") || Path("/")`。这些情况请显式列出域名。路径分流和实际可达性由 Traefik 负责。

服务按 portolan.id、Compose 项目与服务、独立容器名依次识别。副本不一致、缺标或解析失败时修正原身份的所有副本。消失时查看日志中的身份、模式和累计时间，grace 仅累加连续成功扫描之间至多一个轮询周期，失败、重启和重载间隔不计。retain 永久保留，切回 grace 从零开始。需要立即退出时，按原身份恢复并将所有副本设为 `portolan.enable=false`，删除标签不会撤回。

## 上线和回退

1. 按 controller.json 配置授权和实际发布目标。示例 Controller 监听本机回环，需自行提供 HTTPS 反向代理或配置 Controller TLS 并调整两个 Agent 地址。替换示例凭据引用对应的环境变量、地址和目标标识。将 services.yaml 的 docker-one 指向稳定的反向代理入口。
2. 在本目录设置 PORTOLAN_IMAGE、PORTOLAN_FILE_TOKEN、PORTOLAN_DOCKER_TOKEN，先执行 `docker compose up -d file-agent`，确认入口可用，再执行 `docker compose up -d docker-agent`。两个 Agent 使用同一镜像，各自的数据库卷不能混用。代理独占 Docker socket，挂载只读仍需 HAProxy 的 GET 路径限制。不要对外暴露 2375 或把业务容器接入 discovery 网络。
3. 在业务 Compose 服务添加下列标签。无需给 Portolan 配置业务容器 IP 或端口。

```yaml
labels:
  portolan.enable: "true"
  traefik.enable: "true"
  traefik.http.routers.web.entrypoints: public
  traefik.http.routers.web.rule: 'Host("app.example.com")'
```

4. 用 `portolan status sources`、`portolan plan` 和实际入口验证授权及发布。204 只确认快照已接收。全量发现失败时 Controller 沿用上次快照，移交前须确认目的来源最近同步成功且 Ready。原有静态名称用 `portolan transfer edge/app.example.com one-file one-docker` 逐项移交，再移除对应静态声明，保留 File 后端。
5. 回退时恢复获准的 File 声明，确认就绪后反向执行 `portolan transfer edge/app.example.com one-docker one-file`。要直接下线则明确禁用并验证目标已清理，再停 Agent。单独停机不会撤回，保留数据卷。

## 改名

例如从 Compose 身份迁到 `portolan.id=web`，先让新旧身份并行声明相同域名和引用，确认新贡献后用旧身份明确禁用全部旧副本，确认退出再改新引用。无法并行时安排窗口先禁用再启用。retain 下旧身份若已消失，按原身份临时恢复并禁用，避免旧贡献与新后端冲突。迁移域名时先声明 `portolan.hostnames=app.example.com,new.app.example.com`，确认新名发布成功后再移除旧名。直接替换可能导致旧名撤回而新名被拒。
