# portolan

Portolan 是一个面向多环境的声明式服务发布控制器。项目目标、核心模型、首期范围建议及验收场景见[初步需求](docs/requirements.md)。

## Sea 域名发布

`go build ./cmd/portolan` 构建 Agent、Controller 和管理客户端共用的二进制。Agent 以只读身份采集 Gateway API，Controller 对 Caddy、Cloudflare 和 OxiDNS 计算差异、验证归属并执行获准步骤。配置、命令、预期计划和本地验收范围见 [Sea 示例](examples/sea/README.md)。
