# RFC 2136 与 Technitium 互通记录

2026 年 12 月 12 日，在本机 Colima 中运行两个独立的 Technitium DNS Server 15.6.2 容器。镜像为 `technitium/dns-server@sha256:eb48ac5c135f4ab936b536f74f853d53e15ab39ef37fdbc9598a089b90d9f245`。端口只映射至本机回环地址。使用 TCP、HMAC-SHA256 TSIG 和关闭递归请求的精确查询。验证范围限于该版本的本地写入端，不含生产环境、从区同步或缓存失效。

## 主区与授权

在主区 `primary.test` 预置 `_portolan-id.primary.test` 的唯一 TXT `lab-01`。在区域更新选项中对同一把临时密钥设置两条 [Technitium 更新安全策略](https://github.com/TechnitiumSoftware/DnsServer/blob/master/APIDOCS.md#set-zone-options)。

| 授权名称 | 可更新类型 |
| --- | --- |
| `*.apps.primary.test` | A、AAAA、CNAME |
| `*.apps._portolan.primary.test` | TXT |

Adapter 的 Scope 核实主区 SOA 和身份成功。用同一密钥分别尝试向身份名称、`web.apps.primary.test` 增加 TXT，两次都收到验签通过的 REFUSED。再将允许的 `denied.apps.primary.test` A 和上述每一种越权 TXT 合在同一 UPDATE 里，两次仍返回 REFUSED。权威回读确认 `denied.apps.primary.test` 仍为 NXDOMAIN，身份及业务 TXT 原值分别为 `lab-01` 和 `manual`，没有新增 TXT。

## 主区发布与撤回

用临时 Go 测试直接调用 Portolan 的 RFC 2136 Adapter，沿用上述同一密钥。每次 Write 前先 Read，返回 Verified 后再次 Read 检查值、TTL 和逐成员 Proof。以下两个名称共执行 9 次写入，全部 Verified。

| 名称与类型 | 新增 | 修改 | 撤回后另用签名 dig 查询 |
| --- | --- | --- | --- |
| `web.apps.primary.test` A | 192.0.2.8，60 秒 | 192.0.2.9，60 秒 | 仅剩预置的 192.0.2.1，60 秒 |
| 同名 AAAA | 2001:db8::8，60 秒 | 2001:db8::9，120 秒 | NOERROR、空回答，带本区 SOA |
| `edge.apps.primary.test` CNAME | web.apps.primary.test，60 秒 | other.apps.primary.test，120 秒 | NXDOMAIN，带本区 SOA |

撤回后，`web.apps._portolan.primary.test` 和 `edge.apps._portolan.primary.test` 的 TXT 查询均返回 NXDOMAIN 和本区 SOA。业务 TXT 仍为 `manual`，上述回读均为 AA=1。

另在 `pool.apps.primary.test` 创建两个 A（192.0.2.12、192.0.2.13），一次 Write 携带另一成员的 Approved，将两条 TTL 从 60 秒调整为 120 秒，分别撤回成功。对预置的 `alias.apps.primary.test` CNAME 执行 Adopt，读回确认新 Proof 生效，目标和 TTL 不变，随后撤回成功。这两项只验证协议适配层，未在容器联测中执行 CLI 确认流程。

## 别名一致性复测

在提交 `d168ca7` 加入跨查询一致性检查后，使用同版本的本地 Technitium 主区复测。Adapter 创建、修改、撤回 CNAME 均返回 Verified。分别指向双栈目标和不存在的目标时，原名称的 NS、A、AAAA、CNAME 四次查询返回一致的别名和 TTL。撤回后，这四种查询和标记 TXT 查询均返回权威 NXDOMAIN。

提交 `1618391` 增加名称存在性检查后，在相同版本和授权下重建主区。发布前与全部撤回后，`web.apps.primary.test` 仅有手工 TXT，NS、A、AAAA、CNAME 四种查询均返回权威 NODATA（NOERROR、空回答、本区 SOA）。不存在的 `edge.apps.primary.test` 对这四种查询均返回权威 NXDOMAIN。Adapter 为前者创建双栈地址，为后者创建并修改别名，随后逐项撤回，7 次 Write 均返回 Verified。最终手工 TXT 仍为 `manual`，两处标记 TXT 均返回 NXDOMAIN。

## 条件转发区

第一台将 `forward.test` 转发到第二台的同名主区，并在本地预置身份 TXT 和一条 A。分别对第一台发送带签名的查询，结果如下。

| 查询 | 回答 | AA |
| --- | --- | --- |
| `local.apps.forward.test` A | 本地值 192.0.2.2，直查上游同名为 192.0.2.100 | 1 |
| `upstream.apps.forward.test` A | 仅上游有值 192.0.2.101 | 0 |
| `no.apps.forward.test` A | NXDOMAIN，带上游 SOA | 0 |
| `forward.test` SOA | NOERROR，返回上游 SOA | 0 |

即使本地命中具有权威标志，也不能据此确认其余查询的来源。Adapter 在 Scope 检查区域顶点时返回 `untrusted forward.test. SOA response (AA=false rcode=0)`，未进入更新流程。该条件转发配置不在支持范围内。
