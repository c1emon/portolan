# Proposal

## Why

多网卡主机需要只在选定地址上提供 Controller API。Debian 系和 FreeBSD 用户也需要能用系统包管理器安装、升级的版本。

## What Changes

- Controller 顶层 `listen` 兼容原字符串，增加非空地址数组。所有地址共享 TLS、鉴权和调和状态，变更监听仍需重启。启动时先校验 TLS 并绑定全部地址，再初始化业务状态。即使只监听回环地址，单独设置 key 也将报错。
- GitHub Actions 在版本标签上生成 Debian / Ubuntu 的 amd64、arm64 原生 `.deb`、FreeBSD amd64 原生 `.pkg` 和供手动部署的 Linux amd64、arm64 二进制压缩包 `.tar.gz`，连同 SHA256SUMS 上传到同一 GitHub Release。
- v0.5.0 的 BSD 包以 OPNsense CE 26.7.11 所用的 FreeBSD 15.1 amd64 为基准。首版只安装统一的 portolan 可执行文件，不管理服务、配置、数据、软件源或 OPNsense 插件。
- 新增 `portolan version` 供用户和 CI 核对版本。允许重试本工作流的同标签草稿，保护已公开版本。

## Capabilities

### New Capabilities

- `release-packages`：定义版本查询、原生包、Linux 二进制压缩包、校验文件和发布重试行为。

### Modified Capabilities

- `controller-operations`：定义多地址启动、运行失败、重载与关闭行为。

## Impact

涉及 internal/config、cmd/portolan、测试、打包元数据、Actions、README 和配置文档。保留现有容器发布流程。Agent 协议、Caddy 目标 listen 和数据库格式不变。
