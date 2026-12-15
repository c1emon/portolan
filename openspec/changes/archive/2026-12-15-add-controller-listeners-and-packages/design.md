# Design

## Context

Controller 当前使用一个 HTTP Server，重载时直接比较 listen 字符串。现有容器工作流同时响应 main 和版本标签。

## Goals / Non-Goals

多地址仅增加 API 入口。首版共用证书，不做逐地址协议、权限或动态增删。原生包只管理可执行文件，不接管现有服务。

## Decisions

- 仅将 Controller 顶层 listen 解析为排序后的地址列表，按完整地址字符串去重校验，重复即拒绝。重载按列表内容比较。保留现有 host:port 语法，Caddy 连接字段继续使用字符串。
- 明文仅允许回环 IP 或 localhost，绑定后还须确认实际地址为回环。证书和私钥成对加载一次，任一地址要求 TLS 时全组使用 HTTPS。
- 先校验监听配置和 TLS，再绑定全部端口，随后才打开数据库并配置 Engine。现有 Configure 可能保存状态，不能在绑定前调用。初始化完成前不进入 Serve 或 Reconcile。启动失败时释放全部监听。运行中任一监听异常时关闭其余监听，取消并等待唯一的调和循环退出。热重载被拒绝时保留全部原监听。
- CLI 在进入需要配置的命令前处理 version，默认 dev。五个附件均由同一正式标签经 Go 链接参数注入版本。现有独立镜像工作流不在本次版本注入范围。
- Linux 每个架构只构建一次，沿用容器构建的 Go 版本和 CGO_ENABLED=0。将同一可执行文件分别用 dpkg-deb 打成 .deb 和用 tar 打成 .tar.gz，避免两种部署方式的二进制内容不同。
- 按 [OPNsense CE 发布记录](https://docs.opnsense.org/releases/CE_26.7.html) 截至 2026-12-15 的稳定版 26.7.11，固定在 FreeBSD 15.1 amd64 上用 pkg create 打包和 pkg add 验证。命名为 `portolan-<版本>-freebsd15-amd64.pkg`，检查元数据 ABI 为 `FreeBSD:15:amd64`。后续发布前核对稳定版基线，同一标签重试不漂移。
- 独立标签工作流排除删除事件并严格匹配正式版本。测试与打包任务只读，仅汇总发布任务拥有 contents 写权限。按标签串行发布，核实标签仍指向构建提交。通过包含草稿的 [Releases 列表](https://docs.github.com/en/rest/releases/releases#list-releases) 查找同标签记录，用工作流创建者和草稿说明中的工作流标识、提交 SHA 核对归属。
- 重试仅补传或替换本工作流的预期草稿附件，遇到意外附件停止。公开前复核草稿状态、标签指向及六个附件，用本次 SHA256SUMS 检查五个包并比对清单本身。已公开版本一律不改。

## Risks / Trade-offs

- FreeBSD ABI 差异 → 发布说明标明实际构建目标，不推断 OPNsense 兼容性。
- 手工安装的同名文件可能被替换 → 文档提示先核对路径与文件归属，备份旧二进制。

## Migration Plan

原合法单地址配置可直接升级。此前若仅为回环地址配置 key，升级前应补齐匹配证书或删除孤立的 key。启用数组后需重启，回退旧版前恢复字符串。原服务、环境变量和数据由运维人员继续管理。
