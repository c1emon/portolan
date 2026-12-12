# 通过 RFC 2136 发布两个名称

在可权威读回的独立 IN 主区 `apps.example.com` 中，预置唯一一条
`_portolan-id.apps.example.com. 60 IN TXT "apps-internal-01"`。每个区域视图使用不同的身份值。
确保业务及标记路径上没有委派或可能合成结果的通配符。允许 Controller 经 TCP 用同一 HMAC-SHA256 密钥
查询 SOA、NS、A、AAAA、CNAME 和 TXT，并验证包括否定回答在内的响应签名。

为 `publisher.example.com.` 配置以下**精确名称**更新权限，其余更新全部拒绝。

| 名称 | 允许增删的类型 |
| --- | --- |
| `wiki.apps.example.com.` | A、AAAA |
| `docs.apps.example.com.` | CNAME |
| `wiki._portolan.apps.example.com.` | TXT |
| `docs._portolan.apps.example.com.` | TXT |

保持身份 TXT 和业务名下的手工 TXT 只读。服务端必须原子执行整个 UPDATE，拒绝标记更新时业务记录也不能变。
如需授权一组名称，可在专用业务后缀下分别授权，例如 `*.team.apps.example.com.` 和
`*.team._portolan.apps.example.com.`。先核实服务器的子域匹配规则，避免用全区通配授权覆盖保留子树。
顶点地址需另授区域顶点的地址权限和 `_portolan.apps.example.com.` 的 TXT 权限。

1. 修改 [controller.json](controller.json) 中的服务器地址、区域、身份和密钥名，并同步修改 [services.yaml](services.yaml) 中的测试名称和双栈地址。服务器地址必须含端口，IPv6 使用方括号。
2. 用密钥管理工具向 Controller 注入 Base64 编码的 `PORTOLAN_DNS_TSIG`，向 Controller 与管理终端注入 `PORTOLAN_ADMIN_TOKEN`，向 Controller 与 Agent 注入独立的 `PORTOLAN_APPS_TOKEN`。TSIG 不加密流量，请使用受保护网络。
3. 从仓库根目录分别运行 `./portolan controller examples/rfc2136/controller.json` 和 `./portolan agent examples/rfc2136/agent.json`。各自保留独立数据库。
4. 设置 `PORTOLAN_URL=http://127.0.0.1:9080`，运行 `./portolan plan`，核对 `wiki` 双栈地址和 `docs` 别名。先用 `./portolan apply <确认值>` 逐项发布地址，再查看最新计划并确认别名。这两个名称之间没有自动排序。
5. 检查写入端权威回答及对应标记。撤回时先从 YAML 移除别名，再移除地址，最后保留显式的 `publications: []`。分别查看计划并确认删除，清单清空前保留连接、授权和数据库。

接管、共享 TTL、类型切换和退役条件见 [Publisher 合同](../../docs/publisher-contract.md)。
