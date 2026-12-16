## ADDED Requirements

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
