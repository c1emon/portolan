# RFC 2136 与 Technitium 互通记录

2026 年 12 月 12 日，在本机 Colima 中运行两个独立的 Technitium DNS Server 15.6.2 容器。镜像为 `technitium/dns-server@sha256:eb48ac5c135f4ab936b536f74f853d53e15ab39ef37fdbc9598a089b90d9f245`。端口只映射至本机回环地址。使用 TCP、HMAC-SHA256 TSIG 和关闭递归请求的精确查询。验证范围限于该版本的本地写入端，不含生产环境、从区同步或缓存失效。

## 主区与授权

在主区 `primary.test` 预置 `_portolan-id.primary.test` 的唯一 TXT `lab-01`。在区域更新选项中对同一把临时密钥设置两条 [Technitium 更新安全策略](https://github.com/TechnitiumSoftware/DnsServer/blob/master/APIDOCS.md#set-zone-options)。

| 授权名称 | 可更新类型 |
| --- | --- |
| `*.apps.primary.test` | A、AAAA、CNAME |
| `*.apps._portolan.primary.test` | TXT |

Adapter 的 Scope 核实主区 SOA 和身份成功。用同一密钥分别尝试向身份名称、`web.apps.primary.test` 增加 TXT，两次都收到验签通过的 REFUSED。再将允许的 `denied.apps.primary.test` A 和上述每一种越权 TXT 合在同一 UPDATE 里，两次仍返回 REFUSED。权威回读确认 `denied.apps.primary.test` 仍为 NXDOMAIN，身份及业务 TXT 原值分别为 `lab-01` 和 `manual`，没有新增 TXT。

## 条件转发区

第一台将 `forward.test` 转发到第二台的同名主区，并在本地预置身份 TXT 和一条 A。分别对第一台发送带签名的查询，结果如下。

| 查询 | 回答 | AA |
| --- | --- | --- |
| `local.apps.forward.test` A | 本地值 192.0.2.2，直查上游同名为 192.0.2.100 | 1 |
| `upstream.apps.forward.test` A | 仅上游有值 192.0.2.101 | 0 |
| `no.apps.forward.test` A | NXDOMAIN，带上游 SOA | 0 |
| `forward.test` SOA | NOERROR，返回上游 SOA | 0 |

即使本地命中具有权威标志，也不能据此确认其余查询的来源。Adapter 在 Scope 检查区域顶点时返回 `untrusted forward.test. SOA response (AA=false rcode=0)`，未进入更新流程。该条件转发配置不在支持范围内。
