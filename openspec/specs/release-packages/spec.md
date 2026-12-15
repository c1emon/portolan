# release-packages Specification

## Purpose

让用户从 GitHub Release 获取与标签对应的 Debian 系和 FreeBSD 原生安装包，以及供 Linux 手动部署的二进制压缩包。

## Requirements

### Requirement: 查询构建版本

执行 `portolan version` SHALL 只向标准输出写一行版本信息并以 0 退出，无需配置、凭据、数据库或网络。

#### Scenario: Release 附件

- **WHEN** 使用任一正式发布包内的可执行文件运行 `portolan version`
- **THEN** 输出 `portolan vX.Y.Z`，版本与该 GitHub Release 标签完全一致。

#### Scenario: 未注入版本

- **WHEN** 使用未注入版本的开发构建运行 `portolan version`
- **THEN** 输出 `portolan dev`。

### Requirement: 原生安装包

项目 SHALL 提供 Debian / Ubuntu amd64、arm64 的 .deb 和 FreeBSD amd64 的 .pkg。包名为 portolan，版本对应标签去掉 v 后的值。安装和升级不得自动启动服务或覆盖用户配置和数据库。

#### Scenario: Debian 系安装

- **WHEN** 在匹配架构的 Debian 或 Ubuntu 上使用 apt 安装本地 .deb
- **THEN** dpkg 记录正确的版本和架构，用户能执行 /usr/bin/portolan。

#### Scenario: OPNsense 对应的 FreeBSD 安装包

- **WHEN** 为正式版本构建 BSD 包
- **THEN** 以该版本选定的 OPNsense CE 稳定版为基准，文件名标明版本、FreeBSD 主版本和架构，包内 ABI 与目标一致，Release 说明列出目标系统和 ABI。v0.5.0 对应 OPNsense CE 26.7.11、FreeBSD 15.1、`FreeBSD:15:amd64`，文件名为 `portolan-0.5.0-freebsd15-amd64.pkg`。

#### Scenario: FreeBSD 安装

- **WHEN** 在目标 FreeBSD 版本和架构上使用 pkg add 安装该 .pkg
- **THEN** pkg 记录正确版本，用户能执行 /usr/local/bin/portolan version。FreeBSD 安装测试只证明该环境可用。

### Requirement: Linux 手动部署

项目 SHALL 为 Linux amd64 和 arm64 分别提供 `portolan_<版本>_linux_<架构>.tar.gz`，版本为标签去掉 v 后的值。压缩包根目录只包含带执行权限的 portolan，与同版本同架构 .deb 中的可执行文件内容一致。

#### Scenario: 解压运行

- **WHEN** 用户在匹配架构的 Linux 主机上将压缩包解压到空目录
- **THEN** 用户可直接运行 ./portolan，无需安装系统包或额外设置执行权限。

### Requirement: 按标签发布

GitHub Actions SHALL 仅在推送 vX.Y.Z 正式版本标签时，从该标签构建全部原生包和 Linux 二进制压缩包。仓库测试、包检查和附件核验均通过后才能公开对应的 GitHub Release。

#### Scenario: 完整发布

- **WHEN** 测试通过且五个包均通过检查
- **THEN** 对应标签的 Release 提供两个 .deb、一个 .pkg、两个 .tar.gz 以及覆盖全部五个包的 SHA256SUMS。

#### Scenario: 构建或验证失败

- **WHEN** 测试或检查失败、任一包缺失、附件上传失败或草稿附件与本次校验清单不符
- **THEN** 工作流失败，不公开本次草稿。

### Requirement: 发布重试保护

发布工作流 SHALL 只创建新草稿或续用本工作流为相同标签、相同提交创建的唯一草稿，不得修改已公开 Release 或其附件。

#### Scenario: 上传中断后重试

- **WHEN** 同一标签和提交重新执行，找到本工作流此前上传了部分文件的草稿
- **THEN** 复用该草稿，补齐缺失附件，必要时替换本工作流的同名草稿附件。确认五个包和 SHA256SUMS 与本次构建一致后才公开。

#### Scenario: 已公开或草稿归属不明

- **WHEN** 同标签 Release 已公开、标签提交变更、发现多个匹配草稿或无法确认草稿归属
- **THEN** 停止发布并报告原因，不覆盖、删除已有内容或另建同标签 Release。
