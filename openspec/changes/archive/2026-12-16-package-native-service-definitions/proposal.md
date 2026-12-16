# Proposal

## Why

v0.5.0 原生包只安装可执行文件，管理员还要自行编写启动脚本。v0.5.1 作为修订版本补齐服务定义，让包管理器跟踪这些文件，同时保留现有手工部署的启动方式。

## What Changes

- Debian / Ubuntu 的 .deb 提供 systemd 单元，FreeBSD 的 .pkg 提供 rc.d 脚本。两个角色使用独立非特权账户，默认禁用，异常退出后等待管理员处理。
- Linux 使用 systemd 单元直接启动，FreeBSD 由各自的 rc.d 脚本启动。按平台说明凭据配置和轮换。安装和升级不自动启用、启动或重启服务。
- 为未投产环境提供简短的手工切换和回退说明，保留旧服务、配置、凭据和数据库。保持包名、二进制路径、CLI、协议、数据格式和发布附件集合。Linux 压缩包继续只含可执行文件，保留已发布的 v0.5.0。

## Capabilities

### New Capabilities

无。

### Modified Capabilities

- `release-packages` 增加原生包服务定义、显式启用及升级兼容要求。

## Impact

涉及 packaging 下的服务文件、打包脚本、原生安装测试、README 和安装文档。沿用现有正式标签发布流程。本变更不包含发布操作、OPNsense 实机迁移、插件或软件源。
