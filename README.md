# portolan

Portolan 是一个面向多环境的声明式服务发布控制器。项目目标、核心模型、首期范围建议及验收场景见[初步需求](docs/requirements.md)。

## Sea 域名发布

`go build ./cmd/portolan` 构建 Agent、Controller 和管理客户端共用的二进制。Agent 以只读身份采集 Gateway API，Controller 对 Caddy、Cloudflare 和 OxiDNS 计算差异、验证归属并执行获准步骤。配置、命令、预期计划和本地验收范围见 [Sea 示例](examples/sea/README.md)。

## File 来源

File Agent 从一个 YAML 文件采集后端和域名声明。File 和 Sea 可分别负责域名归属与 Gateway 地址，Controller 按入口和来源授权调和。配置、清空语义和升级步骤见 [File 与 Sea 示例](examples/file/README.md)。

## Nacos 来源

Nacos Agent 从一个配置项读取 File 格式的完整 YAML，支持启动读取、周期重试和确认版本追踪。配置、授权、归属移交及日志判读见 [Nacos 来源示例](examples/nacos/README.md)。
