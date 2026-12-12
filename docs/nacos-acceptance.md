# Nacos 来源验收摘要

以下是移除 OxiDNS 前的旧版本验收记录，内网解析结果仅适用于当时的目标。

2026 年 12 月 10 至 11 日，Portolan 完成 Nacos 3.2.4 接口验证及 Sea 实机联测。Nacos 使用与 File 相同的 YAML；在来源授权相同的条件下，两者生成的后端、域名声明和 Caddy 路由一致。

| 场景 | 实测结果 |
| --- | --- |
| 发布与解析 | Sea 和 Nacos 各发布一个域名。两个域名经 Caddy 和现有 Sea Gateway 均通过 IPv4、IPv6 HTTPS 回显验证，OxiDNS 的 A、AAAA 与 Gateway 地址一致。 |
| 公网 DNS | 两台 Cloudflare 权威服务器均返回预期 CNAME。更新 TTL 后记录 ID 保持不变，撤回后两条精确记录均已删除。 |
| 故障与恢复 | 无读权限时接口返回 403，授权后 Agent 自动恢复。配置删除时接口返回 HTTP 200、业务码 20004；删除、读取超时或 YAML 校验失败期间，已有发布保留。Controller 接收后丢失回执，Agent 重启按原版本和相同内容重报，目标保持稳定。 |
| 撤回 | Nacos 发布显式双空列表后，仅撤回本来源的域名，Sea 回显仍正常。移除 Sea 测试路由后，Controller 计划归零。 |

带凭据的 Nacos 读取通过 SSH 加密转发至 8848。VM 直连验证了匿名鉴权响应，原生 HTTPS 接入尚未验证。公网验收覆盖 DNS 生命周期。Nacos 拒绝发布空字符串，成功读取空内容的分支由本地测试服务覆盖。
