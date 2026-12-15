## 1. Controller

- [x] 1.1 解析和校验 listen 字符串与数组，适配现有 Controller 和 RFC 2136 示例测试。覆盖等价重载同时更新其他字段、非法输入及监听变化时整份拒绝。
- [x] 1.2 测试单值和数组的回环 HTTP、全组 HTTPS、混合与通配地址拒绝明文、实际绑定回环检查、孤立或不匹配的证书与私钥。
- [x] 1.3 先校验 TLS 并绑定全部地址，再打开数据库和配置 Engine。模拟第二个端口占用，验证端口释放、数据库未创建或修改、发布目标零访问；测试绑定后初始化失败的清理。
- [x] 1.4 实现共享 API 和单一调和循环，测试跨地址鉴权与状态、监听异常退出和正常停止时的统一关闭。

## 2. 原生包、二进制压缩包与发布

- [x] 2.1 实现无需配置的 portolan version，测试默认 dev 和注入正式标签时的完整输出及退出码。所有发布包注入对应标签。
- [x] 2.2 构建 Debian 系 amd64、arm64 的 .deb，检查元数据、架构和路径，代表性安装后执行 portolan version 核对标签。
- [x] 2.3 在 FreeBSD 15.1 amd64 构建 .pkg，核对文件名、FreeBSD:15:amd64、版本及安装路径，执行 pkg add 和 portolan version。
- [x] 2.4 复用同架构 Linux 可执行文件制作 amd64、arm64 的 .tar.gz，检查解压路径、执行权限和与 .deb 的二进制一致性，抽测 ./portolan version。
- [x] 2.5 增加仅正式版本标签触发的 Actions 工作流，运行测试，汇总五个包、生成并核验 SHA256SUMS，写入 BSD 目标说明，草稿附件核验通过后公开。
- [x] 2.6 按标签串行发布，用测试替身覆盖中断续传、附件缺失或不符、标签移动、草稿归属不明和已公开版本保护。

## 3. 文档和验证

- [x] 3.1 更新 README、配置示例和安装说明，写明 TLS 规则、重启与回退、Linux 手动部署、版本查询、文件冲突及 OPNsense 基线。区分 FreeBSD 验证与 OPNsense 实机验证。
- [x] 3.2 运行 Go 测试和构建、工作流静态检查及 OpenSpec 严格校验，区分本地验证与待 CI 验证项。

## 发布后

- [v0.5.0](https://github.com/c1emon/portolan/releases/tag/v0.5.0) 已核对全部 6 个附件，下载的 5 个包均与 SHA256SUMS 一致。
- [FreeBSD 15.1 amd64 原生安装验证](https://github.com/c1emon/portolan/actions/runs/49556454529/job/152585257684)通过，未验证 OPNsense 实机。
- [容器镜像发布](https://github.com/c1emon/portolan/actions/runs/49556454550)成功，已核对 GHCR 标签 v0.5.0 包含 linux/amd64 和 linux/arm64。
