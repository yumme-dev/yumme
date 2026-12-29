# deploy/cluster-worker — 远程集群接入包

把一个独立 Kubernetes/k3s 集群接入 Yumme 控制面：在该集群内部署一个集群级
`yumme-worker`（每集群一实例，0 PVC 真无状态），通过出站 mTLS 连接控制面
worker 专用入口 `:8443`，替代 SSH 完成应用部署、观测与终端隧道。

## 文件清单

| 文件 | 用途 |
| --- | --- |
| `00-rbac.yaml` | 远程集群 RBAC（与 `deploy/all-in-one/manifests/00-namespace-rbac.yaml` 逐字镜像，`rbac_parity_test.go` 强制一致） |
| `10-yumme-worker.yaml` | `Deployment/yumme-worker` 渲染模板（占位符见文件头注释） |
| `controlplane-worker-exposure.yaml` | 控制面 `:8443` 外部暴露模板（NodePort / LoadBalancer / Ingress TLS 透传，三选一，勿整体 apply） |
| `rbac_parity_test.go` | 双清单 RBAC 一致性校验测试 |

## 三种接入模式（`scripts/join-cluster.sh`）

推荐统一使用 `scripts/join-cluster.sh`（与本包同在发布归档中，保持相对目录
`scripts/` + `deploy/cluster-worker/` 即可），它会渲染占位符、创建 Secret 并
`kubectl apply`：

```bash
sudo bash scripts/join-cluster.sh \
  --mode auto \
  --server https://cp.example.com:8443 \
  --token-file /path/to/register-token \
  --ca-file /path/to/controlplane-ca.crt
```

- **`--mode fresh-k3s`**：目标 Linux 主机尚无集群。脚本安装 k3s（server 模式），
  等待节点就绪后套用 k3s 默认值（StorageClass `local-path`、IngressClass
  `traefik`），再部署 RBAC + worker。`--dry-run` 只打印将执行的动作。
- **`--mode existing-k3s` / `--mode existing-k8s`**：目标集群已存在，绝不安装
  k3s。未显式传参时自动探测默认 StorageClass、Ingress 控制器命名空间与 Pod
  选择器，再渲染清单并 apply。
- **`--mode auto`**：`kubectl` 可连通既有集群时自动选 `existing-k3s`（节点
  kubeletVersion 含 `+k3s`，或本机存在 k3s 二进制/服务）或 `existing-k8s`；
  连不通则选 `fresh-k3s`。

常用参数：`--kubeconfig <path>`、`--namespace <ns>`（默认 `yumme-system`）、
`--image <ref>`、`--storage-class`、`--ingress-class`、`--ingress-namespace`、
`--ingress-pod-selector`、`--disable-network-policy`、`--buildkit-addr`、
`--worker-build-concurrency`。安全约定：注册码走 `--token-file`（推荐）或
`--token`，脚本任何输出（含 `--dry-run` 与错误信息）都不会回显令牌内容。

## 控制面 `:8443` 外部暴露

worker 只做出站连接，控制面无需反向可达 worker，但必须把 `yumme-server` 的
worker 专用端口 `:8443` 暴露给远程集群。该端口是 mTLS 端口，**TLS 必须由
yumme-server 自己终结**，入口层不得终结：

1. **NodePort**：最简单，`--server https://<控制面节点IP>:30843`；
2. **LoadBalancer**：云上/有 LB 时首选；
3. **Ingress TLS 透传**：必须 passthrough（ingress-nginx 的
   `ssl-passthrough` 注解，或 Traefik `IngressRouteTCP` 的 `tls.passthrough`）。

模板见 `controlplane-worker-exposure.yaml`。控制面自带 CA 时把该 CA 证书经
`--ca-file` 传给 join 脚本（渲染为 worker 的 `--server-ca-file`）；控制面使用
公共可信证书时可不传，worker 走系统信任根。

## Ingress NetworkPolicy 选项

- 默认（`--disable-network-policy=false`）：worker 为应用运行命名空间渲染入站
  NetworkPolicy，仅放行同命名空间流量与指定 Ingress 控制器 Pod 的入站流量，
  来源用 `--ingress-namespace` + `--ingress-pod-selector`（`k=v`）精确圈定，
  避免「0.0.0.0/0 放行」式过宽规则。
- `--disable-network-policy`：跳过 NetworkPolicy 渲染（无 NetworkPolicy 能力的
  托管集群或不需要入站隔离时使用）。
- 兼容性提示：worker CLI 参数 `--ingress-namespace`、`--ingress-pod-selector`、
  `--disable-network-policy` 由 Wave 0B（`w0b-worker-netpol`）接入 worker
  二进制；v0.4.0 之前的 worker 镜像不认识这三个参数，需从
  `10-yumme-worker.yaml` 渲染结果中移除后再 apply。

## Kubelet `:10250` 监控权限

worker 以 In-Cluster ServiceAccount 自动抓取各就绪节点 Kubelet 的
`/metrics/resource` 与 `/stats/summary`，用于节点指标与监控曲线：

- Kubelet 通过 authorization webhook 校验请求者，因此 RBAC 需要
  `nodes/metrics`（get）与 `nodes/stats`（get）（两者均已包含在
  `00-rbac.yaml` 的 `ClusterRole/yumme-cluster-worker` 中）。
- 不要给 worker `nodes/proxy`：Kubelet 指标按节点直连 `:10250` 抓取，
  `nodes/proxy` 属于过度授权，本包与 all-in-one 清单均明确禁止。
- 排障：若节点监控无数据，检查 Kubelet `--authorization-mode` 是否含
  `Webhook`、`--anonymous-auth=false` 时 SA Token 是否可达 API server，以及
  worker 到各节点 `:10250` 的网络连通性（防火墙需放行）。

## 双清单 RBAC 同步约定

`deploy/all-in-one/manifests/00-namespace-rbac.yaml` 与本包 `00-rbac.yaml`
必须授予完全一致的规则。任何 RBAC 变更（新增资源、动词或收紧权限）必须
同一提交内同步两份清单，`go test ./deploy/...` 中的
`rbac_parity_test.go` 会在两份清单漂移时失败。禁止项同样双清单生效：
`nodes/proxy`、`pods/attach`、`namespaces` 的 `delete`、`cluster-admin`。
