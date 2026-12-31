

Hygon HCU DRA Driver 是一个 Kubernetes Dynamic Resource Allocation (DRA) Kubelet 插件，以 DaemonSet 方式部署到 HCU 节点，将物理 HCU 注册为 ResourceSlice，并通过 CDI（Container Device Interface） 将设备注入工作负载容器。该方案面向 Hygon HCU 在 Kubernetes 上提供基于DRA （Dynamic Resource Allocation） 与 CDI（Container Device Interface） 的统一设备分配能力。在创建时自动创建并注入 ResourceClaim，由调度器完成设备绑定，节点插件通过 DCGM 发现物理卡、按需创建 vHCU 或整卡，生成 CDI 规范并返回 CDIDeviceIDs，由容器运行时注入 /dev/kfd、/dev/dri 等设备与挂载。该方案将传统 device-plugin 扩展资源路径收敛到 DRA + CDI 体系，并与 hcu-exporter 等组件通过 /etc/vdev/dynamic 等机制保持兼容；部署时需k8s集群版本高于v1.34.0，确认开启 DRA 相关 Feature Gate，节点运行 driver DaemonSet，且容器运行时启用 CDI。

## 4.1 概述

社区已经提供针对Kubernetes DRA（Dynamic Resource Allocation，动态资源分配）功能的支持从而实现 HCU 作负载的动态资源分配。它可以让你在 DRA 模式下获得相比于传统 DevicePlugin 使用方式更便捷的使用体验。

•**物理 HCU 发现与注册****：**通过 DCGM 枚举节点上的空闲物理卡，发布到 ResourceSlice（驱动名 dra.hygon.com）；

•**整卡直通****：**ResourceClaim 不指定 capacity 时，整卡分配，不创建 vHCU；

•**按容量动态切分vHCU****：**在 Claim 中请求 cores / memory 时，Prepare 阶段动态创建 vHCU，Unprepare 后回收；

•**CDI 设备注入****：**Prepare 返回 CDIDeviceIDs，由容器运行时根据 CDI spec 注入 /dev/kfd、/dev/dri/*、hyhal 等；

•**与 hcu-exporter 联动****：**在 /etc/vdev/dynamic/ 维护 HAMI 风格标记文件，供 hcu-exporter 扫描;；

•**状态持久化与清理****：**驱动重启后恢复已 Prepare 的 Claim；定期清理无对应 Pod 的残留 vHCU；

•**设备监控状态管理****：**周期性采集每卡温度、功耗、显存、利用率并评估健康状态；不健康设备自动从 ResourceSlice 摘除（运行中的 Pod 不受影响，但绑定该卡的 Claim 在 Pod 重建/重启时会因调度器找不到设备而 Pending，直到卡恢复）、恢复后自动重新发布，同时通过 DRAResourceHealth 服务向 kubelet 上报设备健康变化，并在摘除时对受影响的 ResourceClaim 发出 Warning Event；

## 4.2 安装部署

本文档涉及的yaml文件可以从社区资源中心进行下载，镜像可以从光源镜像仓库直接拉取。

### 4.2.1 前提条件

•Kubernetes 版本 >= 1.34 并且 DRA Consumable Capacity 和 Dynamic Resource Allocation featuregate 已启用

•底层容器运行时（例如 containerd 或 CRI-O）必须启用 CDI

### 4.2.2 安装

安装 HCU-DRA-Driver

```
# 此项为固定标签,部署设备插件时需要查询此标签 
kubectl label nodes <node-name> hcu=on

# 安装 hcu-dra-driver
kubectl apply -f hcu-dra-driver.yaml

# 验证 hcu-dra-driver 安装状态
root@node1:~# kubectl get po -A |grep hcu-dra-driver
kube-system    hcu-dra-driver-hbfk9                       1/1     Running   0               17h

#验证 DeviceClass是否成功创建
root@node1:~# kubectl get deviceclass
NAME               AGE
hcu-dra.hygon.io   18h

# 检查 HCU 设备是否已发布为 ResourceSlice：
root@node1:~# kubectl get resourceslices
NAME                           NODE    DRIVER             POOL    AGE
node1-hcu-dra.hygon.io-9h4jz   node1   hcu-dra.hygon.io   node1   17h
```

## 4.3 使用方式

HCU-DRA-Driver 支持两种使用模式: DRA原生模式 和 Device Plugin 兼容模式。

### 4.3.1 DRA 原生模式

创建 ResourceClaim 来请求指定 cores 和 memory 的 GPU：

```
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: hcu-claim-basic
  namespace: hcu-dra-test
spec:
  devices:
    requests:
      - name: hcu
        exactly:
          deviceClassName: hcu-dra.hygon.io
          allocationMode: ExactCount
          count: 1
          selectors:
            - cel:
                expression: |
                  device.driver == "hcu-dra.hygon.io" &&
                  device.attributes["hcu-dra.hygon.io"].type == "hcu"
          capacity:
            requests:
              cores: "60"
              memory: "20Gi"
```

在Pod中引用该 ResourceCliam ：

```
apiVersion: v1
kind: Pod
metadata:
  name: hcu-consumer
  namespace: hcu-dra-test
spec:
  restartPolicy: Never
  resourceClaims:
    - name: hcu-claim-ref
      resourceClaimName: hcu-claim-basic  # 引用 ResourceClaim 
  containers:
    - name: app
      image: harbor.sourcefind.cn:5443/hcu/admin/base/pytorch:2.1.0-ubuntu22.04-dtk24.04.2-py3.10
      command: [ "/bin/bash", "-c", "--" ]
      args: [ "sleep infinity & wait" ]
      resources:
        claims:
          - name: hcu-claim-ref
```

### 4.3.2 Device Plugin 兼容模式

该模式需要结合[HAMi-DRA](https://github.com/Project-HAMi/HAMi-DRA) 进行使用。HAMi-DRA 会自动将  Device Plugin 风格的资源请求转换为 DRA ResourceClaim ，可以使用与传统模式完全相同的资源语法。

安装 cert-manager

HAMi-DRA 依赖 cert-manager 提供 TLS 证书，需要提前安装

```
# 安装 cert-manager
kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.14.6/cert-manager.yaml

# 验证 cert-manager 安装状态
root@node1:~# kubectl get po -n cert-manager
NAME                                       READY   STATUS    RESTARTS   AGE
cert-manager-bdcffbc7f-fq8v5               1/1     Running   0          47h
cert-manager-cainjector-7d7978c4c4-jnfrb   1/1     Running   0          47h
cert-manager-webhook-7d5646cb9b-bjqpp      1/1     Running   0          47h
```

安装HCU-DRA-Webhook

```
# 安装 hcu-dra-webhook 及相关配置
helm repo add hami-dra https://project-hami.github.io/HAMi-DRA
helm repo update
helm install hami-dra hami-dra/hami-dra

# 验证安装
$ kubectl get pods -n hami-system
NAME                                     READY   STATUS    RESTARTS   AGE
hami-dra-driver-kubelet-plugin-bzkr4     1/1     Running   0          73m
hami-hami-dra-monitor-7b484d5f95-bxx6z   1/1     Running   0          74m
hami-hami-dra-webhook-64bfdc6b86-fnwtp   1/1     Running   0          74m
```

使用示例：

```
apiVersion: v1
kind: Pod
metadata:
  name: hcu-consumer
spec:
  restartPolicy: Never
  containers:
    - name: app
      image: harbor.sourcefind.cn:5443/hcu/admin/base/pytorch:2.1.0-ubuntu22.04-dtk24.04.2-py3.10
      command: [ "/bin/bash", "-c", "--" ]
      args: [ "sleep infinity & wait" ]
      resources:
        limits:
          hygon.com/hcunum: "1"
          hygon.com/hcucores: "50"
          hygon.com/hcumem: "10240"
```


## 4.4 设备监控状态管理

驱动以可配置周期（默认 30s）通过 DCGM 采集每张物理 HCU 的监控指标（板卡温度、平均功耗、显存用量、算力利用率），并在节点本地维护每张卡的健康状态（Healthy / Unhealthy / Unknown）。

### 4.4.1 健康判定规则

•连续 3 次指标采集失败（卡离线或驱动异常）判定为 Unhealthy；

•板卡温度达到阈值（默认 105℃）判定为 Unhealthy；

•其余情况判定为 Healthy；首次采集前为 Unknown（Unknown 不会被摘除，避免重启抖动）。

### 4.4.2 不健康设备的处理

•**暂停新调度**：Unhealthy 设备立即从 ResourceSlice 中摘除，调度器不会再向其分配新的 Claim；恢复健康后由下一采集周期自动重新发布；

•**存量业务不受影响（仅限 Pod 不重启）**：已 Prepare 的 Claim 与 vHCU 不做任何处置，正在运行的 Pod 继续正常工作，仅在驱动日志中记录告警。**但该设备已不在 ResourceSlice 中，若使用它的 Pod 发生重建/重启（如滚动更新、节点重调度、Pod 被删除重建），调度器无法在 ResourceSlice 中找到 Claim 已绑定的设备，Pod 会一直处于 Pending，直到该卡恢复健康并被重新发布后才能正常调度。** 业务侧如需避免长时间 Pending，应在卡不健康时先停止相关 Pod 的重建，或等待卡恢复后再操作；

•**Event 告警**：设备被摘除时，驱动会为所有仍绑定该设备的 ResourceClaim 生成 `Warning` 事件（Reason 为 `DeviceUnhealthy`），说明摘除原因（温度超阈值 / 连续采集失败）、受影响的 Claim 列表，以及 Pod 重建会一直 Pending 的风险。可通过 `kubectl get events --all-namespaces` 或 `kubectl describe resourceclaim <name>` 查看；

•**上报 kubelet**：驱动实现了 DRAResourceHealth gRPC 服务（Kubernetes 1.34+ alpha，KEP-4680，需在 kube-apiserver 与 kubelet 上开启 `ResourceHealthStatus` 特性门控），健康变化实时推送给 kubelet，最终由 kubelet 填充到 Pod 的 `containerStatuses[].allocatedResourcesStatus` 字段（可通过 `kubectl describe pod` 查看）。

### 4.4.3 DeviceTaint 设备故障隔离与自动恢复

在开启 `DRADeviceTaints` 特性门控（kube-apiserver / kube-scheduler / kubelet 均需开启，Kubernetes 1.34+ alpha）的集群中，驱动会用 `DeviceTaint` 表达设备健康状态，由调度器按 taint effect 自动做出调度/驱逐决策，替代直接从 ResourceSlice 摘除设备的方式：

•**Taint 规范**：key 为 `dra.hygon.com/health`；
  - Unhealthy 设备发布 `NoSchedule` effect（value=`unschedulable`），新任务不再调度到该设备，但已分配的 Claim 仍可正常 resolve（相比直接摘除设备，Pod 重启前不会卡 Pending）；
  - Unhealthy 持续 `DEVICE_TAINT_ESCALATE_SECONDS`（默认 0=关闭）后升级为 `NoExecute` effect（value=`evict`），驱逐已运行且未容忍该 taint 的 Pod；升级后保持 NoExecute 直到设备恢复，避免 NoSchedule↔NoExecute 抖动；
  - Healthy 设备清除 taint 并重置升级计时，恢复调度；
  - Unknown 不视为恢复，保留已发布的 taint，避免探测缺失导致设备被过早重新放行。

•**容忍度**：业务可在 DeviceClass 中通过 `deviceTolerations` 声明容忍特定 taint（如容忍 `NoSchedule` 以接受降级设备），从而控制故障设备上工作负载的去留。

•**特性门控关闭时的降级**：若 apiserver 未开启 `DRADeviceTaints`，发布带 taint 的 ResourceSlice 时 apiserver 会静默丢弃 taint 字段，kubeletplugin 据此返回 `DroppedFieldsError`。驱动识别后自动禁用 taint 发布，回退为 4.4.2 所述"从 ResourceSlice 摘除不健康设备"的既有隔离行为，并仅告警一次，不影响驱动其余功能。

•**状态持久化**：每台设备的隔离起始时间与是否已升级 NoExecute 会持久化到 `<CDI_ROOT>/hcu-dra-driver-taint-state.state`，驱动重启后可继续推进 NoExecute 升级计时，避免重启绕过驱逐。

### 4.4.4 相关配置

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| DEVICE_MONITOR_INTERVAL_SECONDS | 30 | 健康采样周期（秒） |
| DEVICE_MONITOR_MAX_TEMP_C | 105 | 判定不健康的板卡温度阈值（℃） |
| DEVICE_TAINT_ESCALATE_SECONDS | 0 | Unhealthy 持续多少秒后从 NoSchedule 升级为 NoExecute（驱逐已运行 Pod）；0=仅 NoSchedule 不驱逐。需开启 DRADeviceTaints 特性门控 |

驱动日志中会输出健康状态迁移记录，例如：

```
I1105 device health changed: device=hcu-0000-3d-00-0 dvInd=0 Healthy -> Unhealthy (temp=108.5C util=97% memUsed=5120MiB)
```
