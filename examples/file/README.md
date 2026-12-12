# File 与 Sea 联合发布

从仓库根目录运行。按 [Sea 示例](../sea/README.md) 准备目标连接与各自的环境变量凭据，为 File Agent 单独设置 `PORTOLAN_FILE_TOKEN`。三个进程各使用自己的持久数据库。示例的文件路径和数据库路径相对于进程工作目录解析。

```sh
go build ./cmd/portolan
./portolan controller examples/file/controller.json
# 在另两个终端分别启动
./portolan agent examples/file/sea-agent.json
./portolan agent examples/file/agent.json
```

默认配置只发布 Caddy 和 Cloudflare。表中内网记录仅在改用 [controller-private.json](controller-private.json) 时生成，按 [Sea 运行条件](../sea/README.md#运行条件) 配置独立权威区、身份和 TSIG。保留 Sea Agent 的 Gateway 观测，避免同时用 HTTPRoute 声明同名 blog。

| 声明 | 地址由谁维护 | 计划 |
| --- | --- | --- |
| wiki.example.com | File，在 services.yaml 定义 docker-traefik | Caddy 转发至 192.0.2.25:8443，内网 A 记录为 192.0.2.25 |
| blog.example.com | Sea，持续观测 gateway/public | 使用实时 VIP、Caddy 目标默认端口 443；内部 A/AAAA 随 VIP 更新 |

两个域名的公网 DNS 均沿用策略中的 CNAME。Sea 的受管 HTTPRoute 可使用同一后端。File 默认每 10 秒重新打开路径，可用正整数 `pollSeconds` 调整；写入方应在同目录写好完整文件后原子替换。容器使用目录挂载以便看到替换后的文件。

仅列非空 `publications` 会撤回本来源所有后端定义。仅列非空 `backends` 会撤回本来源所有域名声明。完全撤回使用以下单文档内容。

```yaml
backends: []
publications: []
```

文件缺失、读取失败或任一条目无效时，Agent 记录错误并在下一周期重试，Controller 保留最后收到的状态。后端来源撤回或待确认时，`portolan plan` 显示原因，现有依赖发布保留；地址恢复后重新计算。

## 从已有 Sea 配置升级

保存升级前配置和数据库备份，先升级 Controller。在 Sea 原有 Gateway 与监听器绑定上指定唯一入口，并配置两个来源的后端定义权及引用权。Controller 在一次数据库更新中迁移归属、清单及恢复记录。再升级 Sea Agent，保留原有来源 ID 和数据库，配置 `gatewayBackends`，最后启动 File Agent。恢复旧版本时使用升级前的数据库及配置，先核对目标现状。

如果 Sea 已拥有 blog.example.com，先让 File 提交同名声明，确认所选入口、后端和策略后执行显式移交。设好 `PORTOLAN_URL` 与 `PORTOLAN_ADMIN_TOKEN` 后运行：

```sh
./portolan plan
./portolan transfer edge/blog.example.com sea infra-file
./portolan plan
```

两个来源指向相同目标值时，移交只更新归属。删除最后一条 Sea 路由后，File 仍能使用独立观测到的 Gateway 地址。

## 本地验收

从仓库根目录可重跑下列检查。

```sh
go test ./... -count=1
go test -race ./internal/agent ./internal/source/file
go build ./cmd/portolan
openspec validate --all --strict
```

示例测试使用实际配置加载器读取上述 JSON 和 YAML。组合测试在临时 bbolt 数据库、本地认证 HTTP、Kubernetes fake client 和内存发布目标上验证显式移交、最后一条路由退出、VIP 暂缺与恢复。重启测试覆盖回执丢失后的同版本重传，以及拒绝歧义迁移后原状态仍可读取。真实集群、设备和 DNS 服务的部署条件见 [Sea 示例](../sea/README.md)。

## 内网故障恢复实测

以下为移除 OxiDNS 前的旧版验收记录，未验证 RFC 2136。

在 Linux VM 与 Kubernetes Gateway 上，用真实 Caddy、OxiDNS 和独立 bbolt 状态库验证了以下操作。先将一个 Sea 已发布的域名显式移交给 File，保留原 HTTPRoute，使 Sea 在恢复后仍会重报同名声明。

| 故障 | 观测结果 |
| --- | --- |
| 将来源文件移出采集路径，再原样移回 | 三个轮询周期均报告文件缺失。原 DNS 和双栈 HTTPS 服务保持可用；文件恢复后上报版本及内容与原先相同。 |
| 测试代理收到 Controller 接受 File 快照的 HTTP 204，随即断开 Agent 连接 | 下一次上报沿用同一版本，内容逐字节相同，Controller 再次返回 204。 |
| OxiDNS 加载地址更新后，测试代理截住 reload 回执 | 从 DNS 直接读到新地址后向 Controller 发送 SIGKILL。使用原数据库重启，SNI 和 A 各保留一个原受管 ID，Sea 重报后归属仍为 File，双栈 HTTPS 请求返回预期回显。 |

当前版本使用 RFC 2136 标记替身，对应的自动化回归可用 `go test ./tests/integration -run '^TestFileTransferRecoversCommittedDNSUpdate$' -count=1` 单独重跑。该回归用内存 DNS 目标复现写入已生效、回执尚未持久化的中断时序。
