# Design

## Context

当前 Agent 通过 Reporter 在 bbolt 中先保存来源快照和版本，再向 Controller 上报。Controller 保存最近快照、有效声明、归属、移交记录、目标清单和待恢复操作。归属键含 Gateway、监听器和域名；计划器直接读取声明中的地址。

## Goals / Non-Goals

首版通过同一个 Agent 命令支持单文件采集，可与 Controller 同机运行。每实例只读一个完整 YAML 文件；写入方原子替换。Git、Traefik 和 Controller 进程内的第二套采集入口留待后续。

## Decisions

### 配置分工

Agent 配置示例。省略 provider 的已有配置继续选择 Gateway API。File 启动立即读，随后按正数 pollSeconds 重读路径，缺省 10 秒。沿用现有来源专属数据库、凭据引用和候选配置切换流程。

```json
{"provider":"file","source":"infra-file","path":"/etc/portolan/services.yaml","pollSeconds":10,"database":"infra-file.db","controller":"http://127.0.0.1:9080","credentialRef":"PORTOLAN_FILE_TOKEN"}
```

Controller 配置片段，合入现有 platform 和凭据配置。后端 ID 唯一；backendSources 决定定义权，绑定决定引用权和入口。默认值必须属于对应允许范围。

```json
{
  "sourceCredentials":{"infra-file":"PORTOLAN_FILE_TOKEN","sea":"PORTOLAN_SEA_TOKEN"},
  "platform":{
    "backendSources":{"docker-traefik":{"source":"infra-file"},"sea-gateway":{"source":"sea","gateway":"gateway/public"}},
    "bindings":[
      {"source":"infra-file","entrance":"edge","defaultBackend":"docker-traefik","allowedBackends":["docker-traefik","sea-gateway"],"defaultPolicy":"sea-edge","allowedPolicies":["sea-edge"]},
      {"source":"sea","gateway":"gateway/public","listener":"app-https","entrance":"edge","defaultBackend":"sea-gateway","allowedBackends":["sea-gateway"],"defaultPolicy":"sea-edge","allowedPolicies":["sea-edge"]}
    ]
  }
}
```

Sea Agent 用 gatewayBackends 显式配置需持续观测的后端，例如 {"sea-gateway":"gateway/public"}。Controller 对照认证身份及 Gateway 引用校验观测。多实例定义同一 ID 或绑定歧义均在配置加载时拒绝。

### 文件和快照

```yaml
backends:
  - name: docker-traefik
    addresses: [192.0.2.25]
    port: 8443
publications:
  - hostname: blog.example.com
    backend: sea-gateway
```

严格解码一份 YAML mapping，集合存在时必须为列表；只有集合至少含一个条目时才可省略另一集合。两个空列表共同表达完全清空。拒绝未知或重复键、重复对象、多文档、空地址列表、非法 IP 或端口。hostname 沿用具体域名校验；诊断仅带文件位置、条目及原因。稳定排序、归一化 IP 后交给 Reporter。读取或解析失败不调用 Reporter。

在现有快照信封内扩展格式标记、后端观测列表（后端 ID、原始对象、地址、可选端口、待确认原因），就绪声明携带来源对象、具体域名、后端引用和可选策略，保留 Sea 父关联及 Waiting。File 条目的稳定身份取域名或后端 ID，文件路径供追溯。Controller 先校验整个信封、认证身份和版本，再原子保存同版本的观测与发布。逐条授权失败保留受影响对象最后获准状态，不能借全量差异隐式撤销被拒条目。

### 解析和恢复

Controller 在调和时按平台绑定解析入口及后端。归属键采用逻辑入口 ID 与域名；来源 ID 单独保存。后端地址更新重新计算所有引用方。缺失或待确认的后端只阻塞仍依赖它的发布，明确退出的域名仍可撤销。Caddy 优先使用后端端口，再取目标默认端口；DNS 地址记录只取 IP。沿用目标归属、手动确认和写后回读。

## Risks / Trade-offs

短时间内多次替换文件可能只采集到最终状态，符合完整期望状态语义。暂时失去地址时保留已生效服务，由计划显示等待原因。

## Migration Plan

先升级 Controller，再升级 Agent。没有显式逻辑入口的旧绑定沿用旧归属标识；旧快照和旧 Agent 继续经原有绑定解析。旧协议缺少独立观测列表，不能据此撤回新协议后端。切换同一来源到新协议后拒绝降级覆盖。沿用来源版本序列。

为已有 Sea 配置启用显式入口时，由唯一旧 Gateway/监听器绑定映射至新入口。在一次持久化更新中同步已有归属、前所有者、清单引用和待恢复操作的标识；映射冲突或无法确认时拒绝候选配置并保留旧状态。仅改变标识不得触发目标写入。回退涉及新格式数据库时使用升级前的配置与数据库备份，并在恢复写入前核对目标现状。
