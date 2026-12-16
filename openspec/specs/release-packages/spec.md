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

### Requirement: 原生包提供分角色服务定义

从 v0.5.1 起，portolan 原生包 SHALL 随可执行文件安装由包管理器跟踪的 Controller 和 Agent 服务定义。两个角色可独立启停、查询状态和设置开机启用，分别使用自己的配置、凭据环境和进程标识。

#### Scenario: Debian 或 Ubuntu 安装

- **WHEN** 在使用 systemd 的 Debian 或 Ubuntu 上安装 amd64 或 arm64 的 .deb
- **THEN** dpkg 记录 portolan-controller.service 和 portolan-agent.service。两个单元分别调用 /usr/bin/portolan controller /etc/portolan/controller.json 和 /usr/bin/portolan agent /etc/portolan/agent.json。

#### Scenario: FreeBSD 安装

- **WHEN** 在目标 FreeBSD amd64 上安装 .pkg
- **THEN** pkg 记录 /usr/local/etc/rc.d/portolan_controller 和 /usr/local/etc/rc.d/portolan_agent。两个脚本分别调用 /usr/local/bin/portolan controller /usr/local/etc/portolan/controller.json 和 /usr/local/bin/portolan agent /usr/local/etc/portolan/agent.json。

#### Scenario: 显式管理某一角色

- **WHEN** 管理员仅为一个角色准备好运行账户、配置、所需凭据和可写数据路径，并显式启动它
- **THEN** 该角色以非特权身份运行，无需另一个角色的配置。状态查询能确认实际运行状态，停止该角色不会终止另一个角色或留下其自身的工作进程。

#### Scenario: 启动条件不足

- **WHEN** 指定角色缺少运行账户、配置不可读或必要凭据缺失
- **THEN** 服务不能进入持续运行状态，管理员可从状态或日志识别失败。禁止回退到 root、借用另一角色的环境或在诊断中输出凭据值。

### Requirement: 原生包升级与用户文件保留

安装、升级和卸载 SHALL 保留管理员维护的配置、环境文件、证书、私钥及数据库。安装和升级不得自动启用、启动或重启任何角色，不得改写旧服务的启用设置。

#### Scenario: 全新安装和从 v0.5.0 升级

- **WHEN** 主机未启用新角色服务，执行全新安装或从已停止服务的 v0.5.0 原生包升级到 v0.5.1
- **THEN** 两个服务均未启用且未运行。原有二进制路径不变，portolan version 输出 portolan v0.5.1，用户文件内容、归属和权限保持不变。

#### Scenario: 保留手工维护的服务

- **WHEN** 主机已有手工维护的 /usr/local/etc/rc.d/portolan 或本地 portolan.service，管理员按安装指引处理二进制冲突后安装原生包
- **THEN** 原服务定义和启用设置保持不变。安装指引说明如何识别同名文件冲突、停用旧入口后切换及回退，避免同一角色重复运行。

#### Scenario: 卸载服务定义

- **WHEN** 管理员停止并禁用角色后卸载原生包
- **THEN** 包提供的服务定义与二进制一并移除，保留用户文件和独立维护的旧服务脚本。

### Requirement: 角色账户与数据隔离

原生包的服务定义 SHALL 分别使用非特权账户 portolan（Controller）和 portolan-agent（Agent）。安装指引须说明如何配置独立的组和数据目录并验证实际访问权限。

#### Scenario: 同机运行两个角色

- **WHEN** 管理员按指引准备两个角色并启动服务
- **THEN** 两个进程使用不同的非零 UID，能读取各自所需的文件并写入各自数据库。任一角色都不能读取另一角色的私有配置、环境、私钥和数据库，不能修改对方数据目录或包内服务定义。

#### Scenario: 账户配置冲突

- **WHEN** 切换前检查发现两个角色共用 UID、可互读私有文件或数据库指向同一文件
- **THEN** 安装指引要求暂停切换，修正并复查权限。不得自动修改已有数据目录树的归属。

### Requirement: 角色凭据与轮换

包内服务 SHALL 分别使用配置目录下的 controller.env 和 agent.env。允许按平台使用不同的环境文件语法，安装指南须给出各自示例。文件由管理员维护，包不创建或改写。无凭据需求时允许省略。

#### Scenario: 使用已有凭据引用

- **WHEN** 管理员按本平台示例配置 CF_DNS_TOKEN 等合法自定义变量名，并由 JSON 引用
- **THEN** 对应进程获得预期值，无需添加 PORTOLAN_ 前缀。服务不加载另一角色的文件，不执行环境文件中的命令，不在命令参数或日志中暴露凭据值。

#### Scenario: 轮换角色独立凭据

- **WHEN** 管理员在环境文件中更新仅由该角色使用的第三方凭据
- **THEN** JSON 热重载不刷新进程环境。显式重启使用该凭据的角色后新值生效，无需重启另一角色。

#### Scenario: 轮换共享上报令牌

- **WHEN** 管理员通过环境文件轮换某个来源的上报令牌
- **THEN** 安装指南要求协调更新 Controller 和该来源 Agent 引用的令牌值并分别重启。两端值不一致期间允许短暂认证失败，不能接受无效令牌。切换后须确认该来源的新快照被接受，旧令牌失效。

### Requirement: FreeBSD 服务环境变量校验

FreeBSD 的 rc.d 启动脚本 SHALL 仅接受名称匹配 `^[A-Za-z_][A-Za-z0-9_]*$` 的赋值。保留 PATH、IFS、ENV、BASH_ENV、CDPATH、SHELLOPTS、BASHOPTS、HOME、SHELL、LANG、NLSPATH 及以 LD_、LC_、_portolan_ 开头的名称。此规则仅适用于 FreeBSD 包内服务的环境文件。

#### Scenario: 加载普通自定义变量

- **WHEN** 环境文件包含 CF_DNS_TOKEN 等合法非保留名称
- **THEN** 脚本跳过空行和以 # 开头的注释行，按首个等号拆分赋值，保留值中的后续等号和特殊字符，不执行命令或变量展开。

#### Scenario: 拒绝非法或保留名称

- **WHEN** 任一非空非注释行缺少等号、变量名非法或命中保留名称或前缀
- **THEN** 拒绝启动该角色，不得忽略错误或使用部分配置运行。诊断只报告角色、行号和原因，不输出原始行或凭据。

### Requirement: 服务退出与恢复

两个平台的包内服务 SHALL 在进程异常退出、启动失败或管理员主动停止后保持停止或失败状态，自动重试次数为零，允许管理员显式恢复。

#### Scenario: 运行中异常退出或持续启动失败

- **WHEN** 某角色进程崩溃，或其配置错误导致连续手工启动失败
- **THEN** 状态查询不再显示该角色正在运行，没有自动拉起或循环重试，另一角色不受影响。修复后可手工重新启动。

#### Scenario: 主动停止或进程标识失效

- **WHEN** 管理员停止指定角色，或其 PID 已失效或指向无关进程
- **THEN** 不自动拉起该角色，不向无关进程发送信号。仅执行停止操作不改变已有开机启用设置。

### Requirement: 未投产环境手工切换

安装指南 SHALL 说明如何从手工安装或 v0.5.0 包切换到新服务、保留原状态并回退。检查由管理员执行，包不自动迁移数据或接管旧服务。

#### Scenario: 切换前检查

- **WHEN** 管理员准备替换手工二进制或采用新服务
- **THEN** 指南要求先处理同名文件和启用冲突，停止旧实例并保留备份。沿用旧库时按原工作目录确认绝对路径，库缺失、为空或权限不足时暂停切换。新装仍允许首次建库。

#### Scenario: 启动和回退

- **WHEN** 管理员切换服务入口
- **THEN** 指南说明 Controller 启动即可能写入，要求启动前检查待执行动作。停用旧入口后再启动新入口，核对单实例、状态及计划。异常时停止新入口并恢复原部署。
