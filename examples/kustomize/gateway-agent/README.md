# 在 Kubernetes 中运行 Gateway API Agent

此示例使用 Portolan v0.1.0，从 `fxep` 读取 HTTPRoute，向已有的 HTTPS Controller 上报来源 `sea`。Controller 的来源授权和发布目标见 [Sea 示例](../../sea/README.md)。

1. 准备已安装 Gateway API 的集群、已有的业务命名空间 `fxep` 和支持 PVC 动态供应的默认 StorageClass。若需指定存储类，在 `agent.yaml` 的 PVC 中设置 `storageClassName`。Agent 单副本运行，升级采用 Recreate，让旧进程先释放 bbolt 数据库。
2. 修改 `agent.json` 中的 Controller URL，使用 Pod 可达并与服务器证书匹配的名称。如果 Controller 使用私有 CA，将 CA 证书通过 ConfigMap 挂载到 Agent 容器，并把 `SSL_CERT_FILE` 设为该文件的绝对路径。Controller 应已为来源 `sea` 配置匹配的 token 和发布授权。
3. 创建 `portolan-system` 命名空间（若已存在可跳过），在其中准备名为 `portolan-gateway-agent` 的 Secret。下例从本地文件读取来源 token，文件内容须与 Controller 的来源 token 完全一致，包括末尾换行。
4. 保持 `agent.json` 中的 `gatewayBackends` 与 Controller 的 `backendSources` 一致。示例将 `sea-gateway` 映射到 `gateway/public`。如需更换或增加业务命名空间，同时更新 `agent.json` 的 `namespaces` 以及 `rbac.yaml` 中对应的 Role 和 RoleBinding。集群级权限用于读取 Gateway、GatewayClass 和 Namespace。

在仓库根目录运行以下命令，将 token 文件路径替换为实际路径。

```sh
kubectl create namespace portolan-system
kubectl -n portolan-system create secret generic portolan-gateway-agent \
  --from-file=token=/path/to/source-token
kubectl kustomize examples/kustomize/gateway-agent
kubectl apply -k examples/kustomize/gateway-agent
kubectl -n portolan-system rollout status deployment/portolan-gateway-agent
kubectl -n portolan-system logs deployment/portolan-gateway-agent
```

PVC 保存来源上报版本，重新部署同一来源时应复用该 PVC。`kubectl delete -k` 的删除范围包含 PVC。
