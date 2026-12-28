# Installing Kybernate

Kybernate is installed into the cluster with a single Helm chart. The chart is published as an OCI artifact on GitHub Container Registry, and so are the images. Both are public, so no credentials are needed.

| Artifact | Location |
| --- | --- |
| Helm chart | `oci://ghcr.io/kybernate/charts/kybernate` |
| Node agent image | `ghcr.io/kybernate/node-agent` |
| Releases and notes | [github.com/kybernate/kybernate/releases](https://github.com/kybernate/kybernate/releases) |

The chart and all images share one version. Without `--version`, Helm installs the latest release.

### Verify the signatures

The images and the chart are signed with [cosign](https://docs.sigstore.dev/cosign/) by the workflow that builds them, from version 0.13.0 on. To check that they come from this repository:

```bash
for artifact in node-agent charts/kybernate; do
  cosign verify "ghcr.io/kybernate/$artifact:<version>" \
    --certificate-identity-regexp '^https://github\.com/kybernate/kybernate/\.github/workflows/ci\.yaml@refs/(heads/main|tags/v.+)$' \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com
done
```

## Requirements

The cluster is set up with one of the [installation guides](README.md). In particular, on every GPU node:

- The RuntimeClass `nvidia` exists: `kubectl get runtimeclass nvidia`. The node agent uses it to read all GPUs.
- The node carries the label `nvidia.com/gpu.present=true`. The node agent runs only on these nodes.
- `cuda-checkpoint` is installed at `/usr/local/bin/cuda-checkpoint`, as in the host prerequisites.
- containerd is set up for Kybernate as described in [containerd for Kybernate](containerd.md): NRI, CDI, the runtime handler `kybernate` of Kybernate's shim and the CRIU options. The chart value `distribution` (`k3s` by default, `rke2` or `kubeadm`) tells the node agent where containerd and the kubelet of your distribution are.
- The NVIDIA Container Toolkit has generated the CDI specification of the GPUs: `nvidia-ctk cdi list` shows `nvidia.com/gpu=<uuid>` for every GPU. The node agent hands GPUs to containers as CDI devices, which needs containerd 2 with CDI, as shipped by K3s.
- **No NVIDIA device plugin runs.** Kybernate brings its own device plugin. If the NVIDIA device plugin is installed, see [Upgrading from 0.1.0](#upgrading-from-010).
- **The NVIDIA runtime is not containerd's default runtime**, for example through the K3s option `--default-runtime nvidia`. Otherwise every container runs through the NVIDIA runtime, and an image that sets `NVIDIA_VISIBLE_DEVICES=all`, as the CUDA images do, sees every GPU of the node, reserved or not.

## What the chart installs

| Resource | Purpose |
| --- | --- |
| CRD `gpunodes.kybernate.io` | One cluster-wide `GPUNode` per GPU node with the inventory in its status and the reservations in its spec. The chart upgrades it with every release and keeps it on uninstall. |
| DaemonSet `kybernate-node-agent` | Reads the GPUs of its node through NVML and the GPU allocations through the kubelet, publishes both as `GPUNode`, and offers the GPUs to the kubelet as `nvidia.com/gpu` without the reserved ones |
| ServiceAccount and ClusterRole for the node agent | Read nodes, watch pods, write `gpunodes`, `gpuworkloads` and their status |
| ClusterRoles `kybernate-viewer`, `kybernate-editor` and `kybernate-admin` | Read `GPUNode`, `GPUWorkload` and `Model` resources; or also change reservations, suspend or resume workloads, manage models and trigger their actions; or also delete GPUNodes and workloads and read the RuntimeClass and the admission policy. None of them may write a status, on which the node agents act. They are added to the built-in roles `view`, `edit` and `admin`. |
| ValidatingAdmissionPolicy `<release>-gpu-access` | Rejects pods that bypass the device plugin, see [How reservations are enforced](#4-how-reservations-are-enforced), and checks the requests of Kybernate workloads |
| CRD `gpuworkloads.kybernate.io` | One `GPUWorkload` per Kybernate pod, to suspend and resume it, see [Run workloads on the Kybernate pool](#5-run-workloads-on-the-kybernate-pool) |
| RuntimeClass `kybernate` | Pods with it get GPUs of the Kybernate pool. Its handler is Kybernate's shim, or containerd's `runc` without the disk tier. |
| CRD `models.kybernate.io` | Inference servers that the gateway starts on demand, see [Models and the gateway](#7-models-and-the-gateway) |
| Deployment and Service `<release>-gateway`, with `gateway.enabled` | The OpenAI-compatible API for all models, which builds their images, keeps their standbys and starts their replicas. Its ClusterRole creates and deletes pods in the namespaces of models. |
| Optional admission policies | `migratable` only in labelled namespaces, and the narrower scope of `rbac.strict`, see [Optional restrictions](#optional-restrictions) |

The node agent does not request `nvidia.com/gpu`. It sees all GPUs of its node through the RuntimeClass `nvidia` and only has the driver capability `utility`, so it uses no GPU memory and does not block a GPU for other pods.

To learn which GPUs are allocated to pods, the agent reads the kubelet's PodResources API from `<kubelet directory>/pod-resources/kubelet.sock`, the kubelet directory of the `distribution`. The socket belongs to root and only root can connect to it, so the agent runs as UID 0, but without any Linux capabilities, without privilege escalation and with a read-only root filesystem. The directory is mounted read-only. `nodeAgent.kubeletPodResourcesPath` overrides it. For its device plugin, the agent also mounts the kubelet's device plugin directory `/var/lib/kubelet/device-plugins` to register there, and `/var/run/cdi` read-only to check the CDI specification.

For the [warm tier](#5-run-workloads-on-the-kybernate-pool), `cuda-checkpoint` must reach the processes of other containers. The agent therefore runs in the host's PID namespace, with the capability `SYS_PTRACE` and without AppArmor confinement, still not privileged and with seccomp `RuntimeDefault`. It mounts containerd's NRI socket and `cuda-checkpoint` from the host, and gets the driver capability `compute` for `libcuda`. Set `nodeAgent.leases.enabled=false` to run without leases and without these rights.

## 1. Install

### With the Helm CLI

```bash
helm install kybernate oci://ghcr.io/kybernate/charts/kybernate \
  --namespace kybernate-system --create-namespace \
  --set distribution=kubeadm    # k3s (default), rke2 or kubeadm
```

### With the Helm controller of K3s or RKE2

K3s and RKE2 install Helm charts themselves through a `HelmChart` resource, without the Helm CLI. Apply on a server node:

```bash
cat <<'EOF' | kubectl apply -f -
apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata:
  name: kybernate
  namespace: kube-system
spec:
  chart: oci://ghcr.io/kybernate/charts/kybernate
  targetNamespace: kybernate-system
  createNamespace: true
  valuesContent: |
    distribution: k3s    # or rke2
EOF
```

The Helm controller runs the installation as the job `kube-system/helm-install-kybernate`:

```bash
kubectl -n kube-system wait --for=condition=complete job/helm-install-kybernate --timeout=180s
```

Values are set under `spec.valuesContent`, in the same format as `values.yaml`.

## 2. Check

```bash
kubectl -n kybernate-system rollout status daemonset/kybernate-node-agent
kubectl get gpunodes
```

Every GPU node appears with its number of GPUs, the GPUs in the Kybernate pool, the reservations still waiting and the driver version:

```text
NAME     GPUS   RESERVED   PENDING   DRIVER      AGE
gpu-01   2                           <version>   1m
gpu-02   2                           <version>   1m
```

Every GPU node offers its GPUs as `nvidia.com/gpu`, now through Kybernate:

```bash
kubectl get nodes -o custom-columns='NODE:.metadata.name,CAPACITY:.status.capacity.nvidia\.com/gpu,ALLOCATABLE:.status.allocatable.nvidia\.com/gpu'
```

Test a GPU pod. It needs neither a RuntimeClass nor environment variables, the request is enough:

```bash
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: gpu-test
spec:
  restartPolicy: Never
  containers:
    - name: gpu-test
      image: ubuntu
      command: ["nvidia-smi", "-L"]
      resources:
        limits:
          nvidia.com/gpu: 1
EOF
kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod/gpu-test --timeout=180s
kubectl logs gpu-test
kubectl delete pod gpu-test
```

The log shows one GPU, the one assigned to the pod. On a cluster with several GPU nodes, run it once per node by adding `nodeName: <node-name>` to its `spec`.

The full inventory of a node, with model, architecture, memory, PCI address and the connections between its GPUs:

```bash
kubectl get gpunode gpu-01 -o yaml
```

For every GPU, the status shows its `state` and the containers it is allocated to:

| State | Meaning |
| --- | --- |
| `Free` | Not reserved and not allocated to any pod |
| `Regular` | Allocated to a regular pod through `nvidia.com/gpu` |
| `Reserved` | In the Kybernate pool |
| `PendingReservation` | Reserved, but still allocated to a regular pod. It joins the pool once the pod has ended. |

A GPU counts as allocated as long as the kubelet has assigned it to a container, whether or not a process runs on it. `allocatedTo` lists these containers, `processCount` the processes NVML currently sees on the GPU.

The agent reacts at once to changes of the reservations and of GPU pods on its node, and refreshes the whole inventory every minute, every 5 seconds while a reservation waits.

The conditions of the `GPUNode` show whether the node works as expected:

| Condition | `True` | `False`, with the reason |
| --- | --- | --- |
| `InventoryReady` | The last refresh succeeded. | `CollectFailed`: NVML failed. `AllocationsFailed`: the kubelet's PodResources API failed. The status keeps the last known inventory. |
| `DevicePluginReady` | The device plugin is registered with the kubelet. | `ConflictingPlugin`: another device plugin, usually NVIDIA's, serves `nvidia.com/gpu` on the node. `Starting`, `Reregistering` or `RegistrationFailed` while the plugin (re)registers. |
| `CDIReady` | The CDI specification describes every GPU. | `Incomplete`: GPUs are missing, check `nvidia-ctk cdi list`. `Unreadable`: no or no valid specification in `/var/run/cdi`. |
| `RuntimeReady` | containerd is set up for Kybernate. | `Incomplete`: the message names what is missing: the NRI connection, CDI or the runtime handler of the shim, see [containerd for Kybernate](containerd.md). |

`DevicePluginReady` and `CDIReady` exist only with the device plugin enabled, `CDIReady` only with `deviceListStrategy: cdi`, `RuntimeReady` only with the leases.

```bash
kubectl get gpunode gpu-01 -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\n"}{end}'
```

## 3. Reserve GPUs

A GPU is reserved for Kybernate by adding its UUID to `spec.reservedGPUs` of its `GPUNode`. Every entry of `status.gpus` carries its UUID in the field `uuid`:

```bash
kubectl get gpunode gpu-01 -o jsonpath='{range .status.gpus[*]}{.index} {.uuid}{"\n"}{end}'
```

```bash
kubectl patch gpunode gpu-01 --type merge \
  -p '{"spec":{"reservedGPUs":["GPU-00000000-0000-0000-0000-000000000000"]}}'
```

Every GPU can be reserved, also one a regular pod holds right now:

- A GPU that is not allocated joins the pool at once: `Reserved`.
- A GPU allocated to a regular pod waits: `PendingReservation`. The pod keeps it. Once the pod has ended and released the GPU, it joins the pool.

To return a GPU, remove its UUID from `spec.reservedGPUs`.

From the moment of the reservation on, no new pod gets the GPU, see the next section.

## 4. How reservations are enforced

The node agent offers the GPUs to the kubelet itself, as the resource `nvidia.com/gpu`. Regular pods request GPUs exactly as with the NVIDIA device plugin. Reserved GPUs, including those still waiting for their release, are reported to the kubelet as unavailable:

- No new pod gets a reserved GPU. When a pod releases a reserved GPU, it goes to the Kybernate pool and not to the next pod.
- Pods that already hold a GPU keep it until they end.
- The node's allocatable `nvidia.com/gpu` shrinks by the number of reserved GPUs.

The Kybernate device plugin replaces the NVIDIA device plugin. Both register the same resource, so only one of them may run on a node. While the NVIDIA device plugin runs on a node, the node agent does not register its plugin there and logs a warning, until the NVIDIA device plugin is removed.

### Pods with several GPUs

Before the kubelet allocates GPUs, it asks the device plugin which GPUs it prefers. The plugin picks the GPUs that are connected best among each other, in this order: NVLink (more links are better), PCIe switch, PCIe host bridge, across CPU sockets. A pod with one GPU preferably gets a GPU whose NVLink peer is already in use, so that free NVLink pairs stay together for later pods. The connections are those under `links` in the status of the `GPUNode`.

### GPUs with MIG

A GPU partitioned with MIG shows `migEnabled: true` in the status of its `GPUNode`. The Kybernate device plugin does not offer such a GPU, because as a whole it gives a container no compute, and it does not offer MIG partitions yet. Reserving it has no effect, and the node agent logs a warning.

### How GPUs reach the container

With the default `nodeAgent.devicePlugin.deviceListStrategy: cdi`, containerd injects the allocated GPUs as CDI devices, together with the driver libraries and tools such as `nvidia-smi`. GPU pods need no RuntimeClass, a request is enough:

```yaml
resources:
  limits:
    nvidia.com/gpu: 1
```

The alternative `envvar` sets `NVIDIA_VISIBLE_DEVICES` like the NVIDIA device plugin does by default. It needs the RuntimeClass `nvidia` and cannot keep pods away from reserved GPUs: a pod that sets `NVIDIA_VISIBLE_DEVICES` itself sees every GPU of the node.

### Why the admission policy

The NVIDIA runtime hands a container every GPU named in `NVIDIA_VISIBLE_DEVICES`, without asking the kubelet. Any pod with the RuntimeClass `nvidia` could therefore reach a reserved GPU without requesting one. The admission policy `<release>-gpu-access`, enabled by default, rejects pods that use a RuntimeClass of the NVIDIA runtime or set `NVIDIA_VISIBLE_DEVICES`. By default these are `nvidia` and `nvidia-experimental`, the RuntimeClasses K3s creates. If your cluster has more, list them in `nodeAgent.devicePlugin.admissionPolicy.runtimeClasses`; `kubectl get runtimeclass` shows them with their handler. The release namespace and the namespaces in `nodeAgent.devicePlugin.admissionPolicy.exemptNamespaces`, by default `kube-system`, are exempt.

Pods in the exempt namespaces, privileged pods and pods that mount `/dev/nvidia*` from the host can reach every GPU in any case. Keep privileged pods out of namespaces that run regular workloads, for example with the Pod Security Standard `baseline`:

```bash
kubectl label namespace <namespace> pod-security.kubernetes.io/enforce=baseline
```

### Limitations

Compared with the NVIDIA device plugin, the Kybernate device plugin does not yet offer:

- MIG partitions, time-slicing and MPS. Every GPU is offered as a whole. GPUs with MIG enabled are not offered at all.
- Health checks through XID errors. A failing GPU stays offered.

### Keeping the NVIDIA device plugin

To keep the NVIDIA device plugin, disable the Kybernate device plugin and the admission policy:

```yaml
nodeAgent:
  devicePlugin:
    enabled: false
    admissionPolicy:
      enabled: false
```

Reservations are then recorded in the `GPUNode` status but not enforced: the NVIDIA device plugin keeps handing reserved GPUs to new pods.

## 5. Run workloads on the Kybernate pool

Pods with the RuntimeClass `kybernate` get GPUs of the Kybernate pool: the reserved GPUs that no regular pod holds. They request them as `kybernate.io/gpu`, not as `nvidia.com/gpu`:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: model
spec:
  runtimeClassName: kybernate
  containers:
    - name: server
      image: <your inference image>
      resources:
        limits:
          kybernate.io/gpu: 1
```

When the container is created, the node agent leases free pool GPUs to it and injects them as CDI devices, through containerd's NRI. The kubelet does not bind them to the pod, so a suspended workload frees its GPUs for others. For several GPUs, the agent prefers GPUs connected through NVLink. Containers of the pod without `kybernate.io/gpu`, such as sidecars, get no GPU.

The scheduler sees the pool as `kybernate.io/gpu` on every GPU node, with `nodeAgent.leases.slotsPerGPU` slots per pool GPU, 4 by default. More slots than GPUs let more workloads than GPUs share a node, as long as not all of them run at the same time. A container whose GPUs are all taken is not created; the kubelet retries until a workload is suspended or ends.

### Suspend and resume

The node agent creates a `GPUWorkload` with the name of the pod for every such pod. It is deleted together with the pod.

```bash
kubectl get gpuworkloads -A
kubectl -n <namespace> patch gpuworkload model --type merge -p '{"spec":{"state":"Suspended"}}'
kubectl -n <namespace> patch gpuworkload model --type merge -p '{"spec":{"state":"Running"}}'
```

Suspending keeps the processes of the pod alive. `cuda-checkpoint` locks every CUDA process of the pod, moves its GPU memory into the process's host memory and releases the GPUs. Resuming leases GPUs again and copies the memory back. Requests that reach a suspended workload wait until it runs again.

| Phase | Meaning |
| --- | --- |
| `Running` | The processes run on their leased GPUs. |
| `Suspending` | The processes are being locked and checkpointed. |
| `Suspended` | The GPU memory is in host memory, no GPU is leased. |
| `Waiting` | The workload should run, but its GPUs are taken. It resumes as soon as they are free. |
| `Resuming` | The processes are being restored onto their GPUs. |
| `Failed` | A checkpoint or restore failed, `status.message` tells why. |

`status.lastSuspendSeconds` and `status.lastResumeSeconds` show how long the last transitions took. A suspended workload needs as much host memory as it had GPU memory. Users with the role `kybernate-editor`, or the built-in `edit`, may suspend and resume workloads.

### Isolation

The pod annotation `kybernate.io/isolation` decides which GPUs a container sees:

| Isolation | The container sees | Resumes |
| --- | --- | --- |
| `strict` (default) | only its leased GPUs | only on the same GPUs. While they are taken, the workload waits. |
| `migratable` | every GPU of the node's pool, its leased GPUs first in `CUDA_VISIBLE_DEVICES` | on its own GPUs if they are free, otherwise on other free pool GPUs of the same model. |

A process ignoring `CUDA_VISIBLE_DEVICES` could use every pool GPU in a `migratable` container. Use it only for workloads you trust. The pool GPUs a `migratable` container sees are those of the pool when it was created. With `nodeAgent.leases.migratable.requireNamespaceLabel: true`, an admission policy allows `migratable` only in namespaces you labelled:

```bash
kubectl label namespace <namespace> kybernate.io/migratable=true
```

The device plugin of `kybernate.io/gpu` sets the container annotation `kybernate.io/gpu-count` to the number of GPUs a container requested. The node agent reads it when containerd creates the container, so that it needs no call to the API server there: containerd gives a plugin two seconds, and the API server may be slower while etcd is busy. A pod cannot set annotations of its containers, so only containers that requested `kybernate.io/gpu` get GPUs this way. Containers without the annotation, created before Kybernate 0.9.2, are checked against their pod's runtime class and resources.

### Limitations

- A workload moves only between GPUs of the same node.
- A container created while the node agent is not running gets no GPU. Its `GPUWorkload` shows `Failed`; delete the pod to get GPUs.
- A workload must have initialized CUDA before it can be suspended.
- `cuda-checkpoint` cannot checkpoint memory that processes share through `cuMemExportToShareableHandle()`. NCCL allocates its buffers between ranks this way by default, so the checkpoint of a tensor-parallel rank does not finish. Set `NCCL_CUMEM_ENABLE=0` in the container. Between GPUs without peer-to-peer access, NCCL then exchanges data through host shared memory, which `cuda-checkpoint` handles.

  ```yaml
  env:
    - { name: NCCL_CUMEM_ENABLE, value: "0" }
  ```

  Between GPUs with PCIe peer-to-peer access or NVLink, NCCL and the custom all-reduce of vLLM share GPU memory through CUDA IPC. The CUDA driver checkpoints that only in processes that `cuda-checkpoint --launch-job` started. The node agent therefore starts every container with two or more GPUs that way: it mounts `cuda-checkpoint` and `kybernate-launch` from the host and puts them in front of the container's command. `kybernate-launch` copies the job file to `/dev/shm`, because the default AppArmor profile of containerd forbids the processes of a container to open it where `cuda-checkpoint` created it, and then starts the command. The pod annotation `kybernate.io/launch-job: "false"` turns this off, `"true"` turns it on for containers with one GPU. The image needs a glibc-based userland for `cuda-checkpoint`. A suspend of ranks with peer-to-peer access that were not started that way is refused, because it would break the workload. With `NCCL_P2P_DISABLE=1` in the container it goes ahead: the ranks then exchange data through host shared memory, which costs throughput.
- The node agent checkpoints through the checkpoint API of the CUDA driver. If the driver does not offer it, the agent runs `cuda-checkpoint` for every step instead, which takes noticeably longer. Every step that takes longer than five minutes fails (`--checkpoint-timeout` of the node agent). If the processes cannot be resumed afterwards, the workload shows `Failed`; delete the pod.
- Only processes that use a GPU through CUDA can be suspended. If the driver still lists another process of the pod on its GPUs, for example one that renders with Vulkan, the suspend is refused and the workload keeps running.

### When a GPU is free

A GPU goes to the next workload only when the processes of the last one prove that they left it: they ended, or the driver reports each of them as checkpointed.

- A workload that failed on its way back to the GPUs keeps them until its pod is deleted.
- A pod deleted by force, or while its node was out of reach, keeps its GPUs until its processes have ended.
- After the node agent restarted, it asks the driver about every running workload before it leases a GPU. New containers that need GPUs wait a moment and start with the next try of the kubelet. A suspend, a resume or a move to or from disk that the restart interrupted is completed or undone.
- A process that starts to use a GPU in a suspended workload is suspended as well. If that is not possible, the workload shows `Failed`.

## 6. The disk tier

With the disk tier, the node agent writes a suspended workload to the node's disk. Its processes end, GPUs and host memory are free, and the pod keeps running for Kubernetes. Read back, the workload is suspended again and resumes as usual. Images on disk also start new pods without a cold start.

The work is done by Kybernate's containerd shim, a runc shim that writes a container with CRIU to disk and back without containerd or the kubelet noticing. The node agent drives it through containerd's task API.

### Enable

The disk tier is on by default. It needs Kybernate's shim as the runtime handler `kybernate` in containerd and the CRIU options for runc on every GPU node, see [containerd for Kybernate](containerd.md). The condition `RuntimeReady` of each `GPUNode` tells whether the shim is registered. Budgets and the image directory:

```yaml
nodeAgent:
  leases:
    disk:
      imageDir: /var/lib/kybernate/images
      diskBudget: 1Ti        # optional, or a share of the file system such as 80%
      namespaceDiskBudget: 200Gi  # optional, the same per namespace
    ramBudget: 200Gi         # optional, or a share of the host memory such as 50%
```

The node agent marks the image directory with the file `.kybernate-images`. The shim restores only images below a marked directory that belongs to root and that no one else may write to.

An image holds the memory of the processes, the files the container wrote to its root file system and the content of `/dev/shm`. Files with holes keep them, also after a restore. These files may use the disk only up to 5 % free space. If they do not fit or cannot be read, writing the workload fails and it stays suspended in host memory. The shim refuses to restore an image that is not complete.

The handler of a RuntimeClass cannot change. When you switch an installation from runc to the shim, delete the RuntimeClass before the upgrade, the chart creates it again; running pods are not affected:

```bash
kubectl delete runtimeclass kybernate
```

Pods created before the switch keep runc and cannot be written to disk, the node agent refuses with a message in their `GPUWorkload`; recreate them. Keep `imageDir` off the disk of etcd: writing an image can take the disk's whole bandwidth for a while, and etcd then misses its deadlines.

### Write to disk and back

```bash
kubectl -n <namespace> patch gpuworkload model --type merge -p '{"spec":{"state":"Disk"}}'
kubectl -n <namespace> patch gpuworkload model --type merge -p '{"spec":{"state":"Running"}}'
```

A running workload is suspended first, then written to disk. `Running` reads it back and resumes it, `Suspended` only reads it back.

| Phase | Meaning |
| --- | --- |
| `Parking` | The suspended processes are being written to disk. |
| `Disk` | The processes are on disk. Neither GPUs nor host memory are used. |
| `Restoring` | The processes are being read back. Afterwards the workload is `Suspended`. |

`status.image` names the image, `status.lastParkSeconds` and `status.lastRestoreSeconds` show how long the last transitions took. An image is about as large as the host memory of the suspended workload. While a workload is on disk, `kubectl exec` into it fails.

### Start pods from an image

A pod with the annotation `kybernate.io/restore-from` starts from the image of another pod of the same namespace on the same node, instead of starting its program:

```yaml
metadata:
  annotations:
    kybernate.io/restore-from: model     # the pod whose image to restore
spec:
  runtimeClassName: kybernate
  containers:
    - name: server                       # same container name as in the image
      image: <the same image>
      resources:
        limits:
          kybernate.io/gpu: 2            # same number of GPUs as in the image
```

- The pod holds no GPU until it resumes and may resume on any free GPU set of the pool with the same GPU model. Its container gets the devices of every pool GPU for that; treat it like `migratable`.
- One image can start several pods at once, each on its own GPUs.
- With `kybernate.io/standby: "true"`, the pod stays suspended after the restore: a standby that holds host memory but no GPU and resumes in seconds when its `GPUWorkload` is set to `Running`.
- The image of a pod is deleted together with the pod. With `kybernate.io/keep-image: "true"` on the source pod it stays, so that later pods can restore from it after the source pod is gone.
- The node agent deletes a kept image once nothing needs it, see [Kept images](#kept-images).
- `kubectl get gpunode <node> -o yaml` lists the images in `status.images`, with size, part in the page cache, owner and creation time. `status.tiers` shows the use of host memory and disk with the budgets, the host memory of the node and the size and free space of the file system of `imageDir`.

#### Kept images

Every minute the node agent deletes the kept images that nothing needs any more:

- The namespace of the image is gone. Pods restore only from images of their own namespace.
- The source pod was controlled by a `Model`, for example the build pod of section 7, and that model is gone or was replaced by a model of the same name.
- That model is ready with another image, and the image is at least five minutes old. That is the case after a change of the model's template.

An image stays as long as its source pod exists or a pod on the same node with `kybernate.io/restore-from` naming it has not ended, also when one of the reasons above applies. Other kept images stay until you delete them with `rm -r <imageDir>/<namespace>/<pod>`, or their namespace.

A restored process keeps the network addresses it had. Programs whose processes talk to each other through the pod's IP address cannot be restored into another pod. For vLLM, bind the internal sockets to the loopback interface:

```yaml
env:
  - { name: VLLM_HOST_IP, value: 127.0.0.1 }
  - { name: GLOO_SOCKET_IFNAME, value: lo }
  - { name: NCCL_SOCKET_IFNAME, value: lo }
```

### Build an image

`kybernate-build` turns a running inference server into an image for later pods. It waits until the pod is ready, warms the server up with synthetic requests, so that kernels are compiled and CUDA graphs captured for the configured prompt lengths, waits until no request runs and writes the workload to disk. It works with servers that speak the OpenAI chat API, such as vLLM.

Start the server as a Kybernate pod with `kybernate.io/keep-image: "true"`, so that the image stays when the pod is deleted, then run the build as a Job in the same namespace:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata: { name: kybernate-build }
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: { name: kybernate-build }
roleRef: { apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: kybernate-editor }
subjects: [{ kind: ServiceAccount, name: kybernate-build }]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: { name: kybernate-build-view }
roleRef: { apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: view }
subjects: [{ kind: ServiceAccount, name: kybernate-build }]
---
apiVersion: batch/v1
kind: Job
metadata: { name: build-model }
spec:
  backoffLimit: 0
  template:
    spec:
      serviceAccountName: kybernate-build
      restartPolicy: Never
      containers:
        - name: build
          image: ghcr.io/kybernate/node-agent:<version>
          command: ["/usr/local/bin/kybernate-build"]
          args: ["--pod=model", "--port=8000", "--input-tokens=128,1024,4096", "--requests=16", "--concurrency=8"]
```

The role `kybernate-editor` lets the Job set the `GPUWorkload` to `Disk`, the built-in role `view` lets it read the pod. Afterwards, delete the build pod; pods with `kybernate.io/restore-from: model` start from the image on that node.

### Readiness

A restored server may answer its health check before its CUDA state is back. The node agent sets the pod condition `kybernate.io/gpu-ready` to `True` while the workload runs on its GPUs and to `False` otherwise. List it as a readiness gate, so that the pod receives traffic only then:

```yaml
spec:
  readinessGates:
    - conditionType: kybernate.io/gpu-ready
```

### Budgets

- `nodeAgent.leases.ramBudget` limits the host memory of suspended workloads on a node. A suspend that would exceed it first writes the workloads that have been suspended longest to disk and sets their `spec.state` to `Disk`. Without the disk tier, it is refused.
- `nodeAgent.leases.disk.diskBudget` limits the size of all images on a node. Writing a workload that would exceed it is refused; the workload stays suspended.
- `nodeAgent.leases.disk.namespaceDiskBudget` limits the images of each namespace on a node in the same way, so that one namespace cannot take the whole budget.
- They take a quantity such as `200Gi` or a share such as `50%`: of the node's host memory for `ramBudget`, of the file system of `imageDir` for the disk budgets. With nodes of different sizes, a share fits all of them. The node agent computes it when it starts.

### Limitations

- Images belong to their namespace. If it is deleted and created again, the images of the old one are not restored in the new one, and go.
- Images belong to their node. A pod restores only from an image on its own node, on GPUs of the same model, with the same driver.
- Restarting the shim of a container on disk loses it: upgrade Kybernate while no workload is on disk. Running containers keep the shim they were started with.
- CRIU must support everything the processes use. Containers with io_uring, for example, cannot be written to disk; disable it in the workload or block it with a seccomp profile.
- Deleting a pod on disk takes about ten seconds longer than usual.

## 7. Models and the gateway

The gateway serves an OpenAI-compatible API for all models of the cluster and starts their replicas when requests arrive. A model is a `Model` resource with the pod of its inference server. The gateway:

1. builds the model's image on each node that needs one: it starts the pod once on that node, warms it up and writes it to the node's disk, as `kybernate-build` does. Every node builds its own image, because an image restores only on the node it was written on;
2. keeps standbys of the model in host memory, as many as its planner decides, spread over the nodes with an image;
3. answers a request for a model without a ready replica by choosing a node, then resuming a standby there, or restoring the node's image if there is none. When the GPUs of that node are taken, it first drains and ends idle replicas of other models;
4. starts further replicas on the same or other nodes while the replicas are busy, up to `maxReplicas`;
5. ends replicas that had no request for `idleAfter`.

Replicas of a model are stateless: they are ended, not written anywhere, and start again from an image. Workloads whose state must survive use suspend and resume as described above.

### Enable

The gateway needs the leases and the disk tier of section 6:

```yaml
gateway:
  enabled: true
  # Host memory for standbys and cached images on nodes without
  # nodeAgent.leases.ramBudget, a quantity or a share of each node's host
  # memory such as 30%.
  defaultRamBudget: 30%
```

It runs as a Deployment with one replica in the release namespace, with the Service `<release>-gateway` on port 80. Clients use it like any OpenAI-compatible server: `GET /v1/models` lists the models, `POST /v1/chat/completions`, `/v1/completions`, `/v1/embeddings` and the other `POST /v1/...` endpoints are forwarded to a replica of the model named in the field `model`, also in multipart requests such as audio transcriptions. Responses are streamed as they come. Prometheus metrics are on port 9090 of the Service, `kybernate_gateway_*`.

### Names and API keys

Clients name a model in the field `model` as `<namespace>/<name>`, for example `ml/qwen` or `ml/Qwen/Qwen3-8B`, for the name of the `Model` and every entry of `servedNames`. The gateway hands the server the name without the namespace, so the server serves the names as they are in the `Model`.

The names alone, such as `qwen`, work too, for models in the namespaces of `gateway.shortNames.namespaces`. By default these are all namespaces; when models in different namespaces serve the same name, the oldest model gets the requests for it and the others report the conflict in `status.message`. A name alone never reaches into another namespace: `<namespace>/<name>` always leads to the models of that namespace, and an entry of `servedNames` that reads like a name of another namespace with models, such as `ml/qwen` in the namespace `dev`, is not served alone. Limit short names to namespaces you trust, so that no other namespace can take a name over:

```yaml
gateway:
  shortNames:
    namespaces: [ml]     # [] for none
```

A model with API keys takes only requests that send one of them as `Authorization: Bearer <key>`; others get 401. Only the SHA-256 hash of a key is stored in the `Model`:

```bash
KEY=$(openssl rand -hex 32)
printf %s "$KEY" | sha256sum      # the hash for spec.access.apiKeys
```

```yaml
spec:
  access:
    apiKeys:
      - name: chat-frontend
        sha256: <hash>
```

`gateway.requireAPIKeys: true` refuses requests for models without keys. The gateway keeps the `Authorization` header to itself: the server never sees the keys of the clients, and it must not ask for a key of its own.

### NetworkPolicies

API keys only help if clients cannot call the pods of a model directly. With a CNI that enforces NetworkPolicies, such as the one built into K3s, Canal or Cilium:

```yaml
gateway:
  networkPolicy:
    enabled: true
    # Optional: who may call the gateway's API, for example the ingress controller.
    from:
      - namespaceSelector:
          matchLabels: { kubernetes.io/metadata.name: kube-system }
    # Optional: who else may reach the pods of models, for example Prometheus.
    modelsFrom:
      - namespaceSelector:
          matchLabels: { kubernetes.io/metadata.name: monitoring }
```

The gateway then keeps the NetworkPolicy `kybernate-models` in every namespace with models: only the gateway and `modelsFrom` reach pods with the label `kybernate.io/model`. It deletes the policy with the last model of the namespace. The probes of the kubelet come from the node and stay allowed in common CNIs.

### A model

```yaml
apiVersion: kybernate.io/v1alpha1
kind: Model
metadata:
  name: qwen
  namespace: ml
spec:
  placement:
    nodeNames: [gpu-node-1, gpu-node-2]   # or nodeSelector, or nodeName for one node
    images: OnDemand              # or Everywhere
  port: 8000                      # HTTP port of the server
  servedNames: ["Qwen/Qwen3-8B"]  # more names for the field model
  maxReplicas: 2
  maxStandby: 2
  idleAfter: 5m
  build:
    inputTokens: [128, 1024, 4096]
  template:
    spec:
      runtimeClassName: kybernate
      containers:
        - name: vllm
          image: vllm/vllm-openai:latest
          args: ["--model", "Qwen/Qwen3-8B", "--served-model-name", "qwen", "Qwen/Qwen3-8B"]
          env:
            - { name: VLLM_HOST_IP, value: 127.0.0.1 }
            - { name: GLOO_SOCKET_IFNAME, value: lo }
            - { name: NCCL_SOCKET_IFNAME, value: lo }
          readinessProbe:
            httpGet: { path: /health, port: 8000 }
          resources:
            limits:
              kybernate.io/gpu: 1
```

- The server must serve the model's name and every name in `servedNames`. The gateway forwards requests unchanged, except that it removes the namespace from the field `model` and the header `Authorization`, see [Names and API keys](#names-and-api-keys).
- The gateway adds its labels, the annotations of section 6 and the readiness gate `kybernate.io/gpu-ready` to the pods and pins each pod to the node it chose. `nodeSelector` and `affinity` of the template are dropped; use `placement`. The pods belong to the model and are deleted with it.
- The template follows the rules of the disk tier: CRIU must support the server, and its internal sockets must use the loopback interface.
- `kubectl get models -A` shows the phase, the nodes, the ready replicas and the standbys. `status.nodes` has an entry per node with the phase of its image, the image, its replicas, standbys and plan. `status.pods` lists the pods with their node and their roles `Build`, `Standby` and `Replica`, `status.lastActivation` the last start on demand with its node, source and duration.
- Changing the template builds a new image on every node that has one. Until a node's new image is ready, replicas there start from its previous one. The node agent deletes the old image, see [Kept images](#kept-images).

| Field | Default | Meaning |
| --- | --- | --- |
| `nodeName` | | Short for `placement.nodeNames` with one node. |
| `placement.nodeNames`, `placement.nodeSelector` | all nodes | The nodes the model may run on. Without both and without `nodeName`, every node whose Kybernate pool has enough GPUs for a replica. |
| `placement.images` | OnDemand | `OnDemand` builds on one node first and on another node only when a replica is needed and no node with an image has room. `Everywhere` builds on every node of the placement ahead of time. |
| `placement.maxReplicasPerNode` | 0 | Replicas on one node at most; 0 means no limit. |
| `minReplicas` | 0 | Replicas that run in any case, also without requests. `idleAfter` ends replicas only down to it. |
| `maxReplicas` | 1 | Running replicas at most, on all nodes together. A replica with `requestsPerReplica` requests in flight starts another one. |
| `requestsPerReplica` | 8 | Concurrent requests one replica serves well. |
| `minStandby`, `maxStandby` | 0, 2 | Bounds of the standbys the planner keeps, on all nodes together. |
| `priority` | 1 | Weight of the model in the planner; 0 keeps only `minStandby`. |
| `idleAfter` | 5m | A replica without requests for this long ends. |
| `maxQueue` | 100 | Requests that wait for a replica; more get 429. |
| `queueTimeout` | 10m | How long a request waits for a replica before it gets 503. |
| `build.disabled` | false | Write the image without a warm-up, for servers without the OpenAI chat API. |

### Nodes and images

A node of the placement takes new pods of the model unless it is cordoned, not ready, has fewer pool GPUs than a replica needs, offers no Kybernate leases, or has a `NoSchedule` or `NoExecute` taint that the template does not tolerate. `status.nodes` then shows the node as `Unavailable` with the reason; its image stays for later, and its running replicas end as usual when idle.

Every node builds its own image of the model. An image holds the processes of the server with their memory, their GPU state and the mounts of the container; it restores only on a node with the same GPU chip, the same CPU features, the same kernel, driver and runtime, and the same host paths. Building on each node keeps those questions out of the way. With a [registry](#8-the-registry-and-migration), a node whose profile equals that of a node that built the image fetches it from there instead. The price is a build per node: with `images: OnDemand`, the first node builds when the model is created, a further one when no node with an image has room for a replica; with `images: Everywhere`, all available nodes build ahead of time. `gateway.maxBuilds` limits the builds that run at the same time in the cluster, so that downloads of the weights and the disks are not all busy at once; `status.stats.buildSeconds` is the mean time of a build.

### How a request finds a replica

The gateway sends a request to the ready replica with the fewest requests in flight, on any node. Without a ready replica the request waits in the model's queue, and all waiting requests share one start:

1. **Node:** the gateway estimates for each node with an image the time to a ready replica: from a standby on that node, from the image in its page cache or from disk, plus the starts already queued on the node, plus a few seconds for every replica of another model that must end. Nodes within ten percent of the fastest count as equal; of those, the one with fewer replicas of the model wins, so that a model spreads over its nodes. A node where a start failed is left out for a while. If no node with an image has room, the gateway builds the image on another node of the placement.
2. **GPUs:** if the chosen node has too few free pool GPUs, the gateway ends replicas of other models: idle ones first, the least recently used first. Busy replicas are drained: they get no new request, their running requests and streams finish, and then their pod ends, after `gateway.drainTimeout` at the latest. A model keeps its replica while requests wait for it. Running pods that are not replicas of a model are never ended.
3. **Start:** a standby resumes on the free GPUs, which takes seconds. Without a standby, a new pod restores the node's image, faster when the image is in the page cache.
4. **Further replicas:** when the replicas are busy, more start, one after the other, up to `maxReplicas`, each on the node chosen as above. Each node does one start at a time, first replicas before further ones, then builds and standbys, because parallel resumes share the bandwidth of the host memory; different nodes start in parallel.

### Readiness of the nodes

`status.nodes[].readiness` tells for every node how the next replica of the model would start there right now, the same estimate the gateway uses to pick a node:

| `source` | Meaning |
| --- | --- |
| `Standby` | A standby waits on the node. |
| `Cache` | The node's image is in its page cache. |
| `Disk` | The node's image is on its disk only. |
| `Fetch` | The node has no image yet, but the registry has one for its profile; a replica there waits for the fetch. |
| `Build` | The node has no image yet; a replica there waits for a build. |
| `Building` | The node's image is being built or fetched. |
| `NoRoom` | The GPUs of the node are taken by replicas that cannot end now. |
| `Limit` | The node runs `placement.maxReplicasPerNode` replicas of the model. |
| `Unavailable` | The node takes no new pods of the model; `reason` tells why. |

`seconds` is the expected time to a ready replica, `freeGPUs` the free pool GPUs of the node, and `evict` the replicas of other models that would end for it. The planner writes it every minute, and right after a replica of the model started. The times come from `status.stats.nodes`, the measured start times per node; a node without measurements takes the means of the model.

### Actions

Annotations on a `Model` ask the gateway for an action. Whoever may patch the model, for example with the role `kybernate-editor`, may set them; the dashboard does the same. The gateway carries the action out, removes the annotation and writes the result to `status.lastAction`.

| Annotation | Action |
| --- | --- |
| `kybernate.io/wake: "<anything>"` | Start a replica on the node that is ready fastest, unless one runs or starts. It ends after `idleAfter` like any other. |
| `kybernate.io/end-replica: "<pod>"` | Drain and end this replica now. Refused if it would leave fewer than `minReplicas`. |
| `kybernate.io/end-idle: "<anything>"` | End every replica without requests in flight now, down to `minReplicas`. |
| `kybernate.io/build-on: "<node>"` | Build the image on this node of the placement, also with `images: OnDemand`. |

```bash
kubectl -n ml annotate model qwen kybernate.io/wake="$(date -u +%FT%TZ)"
kubectl -n ml get model qwen -o jsonpath='{.status.lastAction}'
```

To keep a model off its GPUs, set `minReplicas: 0` and end the idle replicas with `kybernate.io/end-idle`. GitOps tools that compare annotations should ignore `kybernate.io/*` annotations of models, for example with `ignoreDifferences` in Argo CD.

### The standby planner

Every minute the planner decides per node how many standbys each model keeps and which images stay in the page cache. A model with images on several nodes counts its standbys on all of them together: the first standby on the first node, the second on the second node, and so on, each valued as that standby of the model; `minStandby` and `maxStandby` are shared out over the nodes the same way. It learns from the requests: their rate, how often a model needs another replica (a demand event), a profile over the hours of the week, how many replicas a model needed in the minute after a start, and the measured start times from standbys, from cached images and from disk. These statistics are in `status.stats` of the model, written at most once a minute, so that they survive a restart of the gateway; single requests are only counted in the metrics.

The value of the k-th standby of a model is the waiting time it saves per hour: the expected demand events, times the share of them that need at least k replicas, times the requests the k-th replica serves in its first minute, times the time a standby saves against the image. The expected demand is the larger of the recent rate and the weekly profile of the coming hour, so that a known morning rush is prepared for before it starts. A cached image saves the difference between disk and page cache for every start that finds no standby. The planner fills the node's host memory budget by value per byte. The budget is `nodeAgent.leases.ramBudget` of the node, less the host memory of other suspended workloads, or `gateway.defaultRamBudget`, as a share of the node's host memory if given in percent. A model in frequent demand with large peaks gets several standbys, a rarely used one memory only when the others have what saves them time.

To keep things calm, it changes at most one thing per node and minute, and a standby or cached image gives way to another only when that is worth at least 1.5 times as much per byte and the existing one is ten minutes old. `status.nodes[].plan` of a model shows the plan per node and its reason. Used standbys are refilled from the image in the background, one after the other.

### Limitations

- Without a registry, each node builds its own image. A replica on a node without an image waits for that node's build or fetch.
- The start times in `status.stats` are means over all nodes of a model. On nodes of very different speed the choice of the node is less precise.
- The gateway keeps its routing state in memory and runs as one replica. While it restarts, requests fail; waiting requests are lost.
- The planner estimates the host memory of a standby from the size of the image.
- The node agent deletes the images of deleted models and older templates, see [Kept images](#kept-images).

## 8. The registry and migration

An OCI registry lets nodes share images and lets stateful workloads move to a new pod. Any registry that stores OCI artifacts works, for example Distribution, Harbor, Zot, GitHub's or a cloud provider's. Images are large: an image holds the memory of the server, often tens of GiB.

### Enable

```yaml
registry:
  repository: registry.example.com/kybernate
  secretName: kybernate-registry     # kubernetes.io/dockerconfigjson, in the release namespace
  caSecretName: ""                   # Secret with ca.crt for a private CA
  plainHTTP: false                   # only for test registries
```

```bash
kubectl -n kybernate-system create secret docker-registry kybernate-registry \
  --docker-server=registry.example.com --docker-username=… --docker-password=…
```

The node agents and the gateway use the same settings. The registry needs the disk tier.

### Node profiles

A checkpoint restores only on a node that matches the one it was written on. Every node agent therefore writes `status.profile` into its GPUNode:

- the kernel release and the NVIDIA driver;
- the PCI device IDs of the GPUs; two GPUs with the same product name can be different chips;
- the CPU model and a hash of its flags;
- the number of CPUs and of those with `thermal_throttle`, because containerd masks a path per CPU;
- whether `/sys/devices/virtual/powercap` exists;
- hashes of the host's `criu`, `runc` and `cuda-checkpoint`;
- the format version of Kybernate's images, which changes only when a release can no longer restore older images.

`status.profile.hash` identifies the profile. Images move only between nodes with the same hash. A node whose profile is incomplete (`complete: false`, see `missing`) shares nothing.

```bash
kubectl get gpunodes -o custom-columns=NODE:.metadata.name,PROFILE:.status.profile.hash,COMPLETE:.status.profile.complete
```

Nodes of the same cloud instance type with the same image of the operating system usually share a profile; a mixed fleet usually does not.

The profile also guards the images on a node's own disk. Every image records the profile it was written on, and a node restores only images of its current profile. When an update changes the profile, for example a new driver after a reboot, a new kernel or a new image format of Kybernate, the node agent drops the images of the old profile from `status.images` and deletes them. A model's nodes then build their images anew, or fetch them from the registry. Only the image of a pod that still runs stays: a workload suspended to disk without a reboot reads its own image back. Images written before Kybernate 0.9.1 record no profile and are deleted the same way. With an incomplete profile, the node keeps and restores its images as before.

Keep the NVIDIA driver out of unattended upgrades on GPU nodes, as described in [host prerequisites](ubuntu/host-basis.md#2-nvidia-driver). An update of the driver packages without a reboot leaves the running kernel module behind the libraries, and CUDA fails on the node until it reboots. The new driver also changes the node's profile, so its images are built anew.

### Images of models

After a node built the image of a model, its agent pushes the image to `<repository>/models/<namespace>/<model>:<template hash>-<profile>`. Before the gateway builds on another node, it checks whether the registry has the image for that node's profile:

1. **Fetch:** If the registry has it, the gateway adds it to `spec.fetchImages` of the node's GPUNode, and the agent fetches it.
2. **Check:** Every file is checked against its digest, and the profile against the node's own.
3. **Take over:** Once the image is in place, the gateway takes it over like a built image. `status.nodes[].imageSource` then shows `Registry` instead of `Build`, and `status.stats.fetchSeconds` is the mean time of a fetch.

A node with the same profile also waits while another node builds the image, rather than building it a second time. If a fetch fails, the node builds after all and does not fetch that image again for 30 minutes. A failed fetch can be an unreachable registry, a digest that does not match, or a different profile.

A fetch writes into `.fetch` below the image directory first and moves the image into place only after all checks have passed. An incomplete or damaged copy is therefore never used. A fetch takes the size of the image from the disk budget before it starts and is refused if the budget has no room for it. `status.transfers` of a GPUNode lists the recent pushes and fetches.

### Signed images

Whoever may push to the registry could put an image there that nodes of a profile fetch. Therefore nodes fetch only images that a node agent of the cluster pushed and signed. This is on as soon as a registry is set:

```yaml
registry:
  signing:
    enabled: true       # the default
    secretName: ""      # empty: a job creates a key once
```

Without `secretName`, a job of the chart creates the Secret `<release>-image-signing` before the node agents start, if it does not exist yet. It runs as a Helm hook of installations and upgrades, and also with tools that only render the chart. Later runs keep the key, and so does an uninstallation. If you skip hooks, create the Secret yourself.

The node agents sign every image they push with an HMAC over the repository, the tag, Kybernate's annotations and every file, with a key from a Secret. Before a fetch they check the signature; an image without a valid one is not fetched, and the node builds its own. Clusters that share images need the same key: create a Secret with the key `key`, at least 32 bytes, in each cluster and name it in `secretName`. An image is valid only under the tag it was signed for, which holds the template and the profile, so nobody can pass off an old image as the current one. Images pushed before signing was turned on, or signed by Kybernate 0.12 or older, whose signatures did not cover the tag, are built once more.

When the current template of a model is ready on a node, the gateway deletes the images of older templates from the registry. When a model is deleted, the gateway deletes all its images. Both need a registry that allows deletes. Images of models deleted while the gateway was not running stay; a retention policy of the registry removes them.

### Moving a stateful workload

Every pod with Kybernate's runtime class can be moved to a new pod, on the same node or on another node with the same profile. Its memory, its GPU state and its open files move with it.

1. Export it:

   ```bash
   kubectl -n ml patch gpuworkload trainer-0 --type merge -p '{"spec":{"state":"Exported"}}'
   kubectl -n ml get gpuworkload trainer-0 -o jsonpath='{.status.phase} {.status.export}'
   ```

   The workload is suspended and written to disk (`Parking`), then pushed to `<repository>/workloads/<namespace>/<pod>` (`Exporting`), every export under its own tag, and is `Exported`. The node agent records the export in the Lease `kybernate-migration-<pod>` of the namespace.

2. Create the new pod with the annotation `kybernate.io/migrate-from: trainer-0`. It must have the same containers and the same GPU requests. Its node agent takes the Lease, fetches the workload, checks it and restores it. Until the workload is fetched, the container fails to start and the kubelet tries again. The new GPUWorkload shows `status.migratedFrom`, and the artifact is deleted from the registry once the workload runs.

3. Delete the old pod.

For a StatefulSet, put `kybernate.io/migrate-from: self` into the pod template. Export the pod, then delete it. The pod the StatefulSet creates in its place continues the workload, on any node with the same profile. Without an export, the pod starts fresh.

**Fencing.** Exactly one pod continues an exported workload: whoever takes the Lease first. Until another pod has taken it, the old pod can go back to `Running`; it takes the Lease itself, and the export is dropped. Once another pod has taken it, the old pod stays `Exported`, `status.export.takenBy` names the new pod, and every further state change is refused. A third pod that asks for the same workload does not start.

If the new pod is deleted before the workload ran in it, nothing is lost: the export stays, and another pod, or the old one, can take it over. From the moment the workload runs in the new pod, the export is used up:

- The old pod never runs again, also after the new one is gone. Delete it.
- If a container of the new pod restarts, it starts fresh like in any other pod. It does not go back to the state of the export, which is older than what the container did since.

Kubernetes deletes the Lease when both pods are gone. Do not delete it earlier: without it, nobody can tell whether another pod continues the workload, and the old pod refuses to run. To move the workload again, export it from the new pod.

### Limitations

- Moving between two different nodes is only as good as the profile. Nodes with equal profiles that differ in something the profile does not cover may fail to restore. A model's node then builds after all; a moved workload fails to start and stays exported.
- An exported workload keeps its connections only within the pod. Clients reconnect to the new pod.
- Images of models deleted while the gateway was not running stay in the registry.

## Optional restrictions

The defaults keep a simple setup simple. Clusters shared by several teams can narrow things further:

| Value | Effect |
| --- | --- |
| `nodeAgent.leases.migratable.requireNamespaceLabel: true` | `kybernate.io/isolation: migratable` only in namespaces labelled `kybernate.io/migratable=true`, see [Isolation](#isolation). |
| `rbac.strict: true` | Admission policies narrow Kybernate's own components: a node agent changes only the `GPUNode` of its node and the `GPUWorkloads` on it, the gateway creates only pods of `Models`, and only both set `spec.fetchImages` and `spec.cachedImages` of a `GPUNode`. The node of an agent comes from its service account token, which names it from Kubernetes 1.32 on. |
| `rbac.aggregateToDefaultRoles: false` | `kybernate-viewer` and `kybernate-editor` are no longer part of the built-in `view` and `edit`; grant them one by one. |
| `gateway.shortNames.namespaces`, `gateway.requireAPIKeys`, `gateway.networkPolicy` | See [Names and API keys](#names-and-api-keys) and [NetworkPolicies](#networkpolicies). |

Ephemeral containers, for example from `kubectl debug`, may not set `NVIDIA_VISIBLE_DEVICES` in the namespaces the admission policy covers. Variables that a pod takes from a ConfigMap or Secret through `envFrom` are not checked, because the policy cannot see them. With `deviceListStrategy: cdi` they reach no GPU anyway, as long as the NVIDIA runtime is not containerd's default.

## Update

```bash
helm upgrade kybernate oci://ghcr.io/kybernate/charts/kybernate --namespace kybernate-system
```

Helm keeps the values you set at installation. Add `--reset-values` to start again from the defaults of the new release.

With the Helm controller of K3s or RKE2, a `HelmChart` resource without `spec.version` installs the latest release, but only when the resource changes. Applying it again unchanged does nothing. To pick up a new release, delete the installation job. K3s creates it again and upgrades to the latest release:

```bash
kubectl -n kube-system delete job helm-install-kybernate
kubectl -n kube-system wait --for=condition=complete job/helm-install-kybernate --timeout=180s
```

The chart upgrades the CRD together with everything else.

### Upgrading to 0.10

- **The disk tier is on by default** and the RuntimeClass `kybernate` uses Kybernate's shim. Register the shim in containerd first, see [containerd for Kybernate](containerd.md), and delete the RuntimeClass before the upgrade if it still uses runc: `kubectl delete runtimeclass kybernate`. To stay without the disk tier, set the values of [Without the disk tier](containerd.md#without-the-disk-tier).
- **Paths come from `distribution`.** The default `k3s` sets containerd's socket of K3s, which earlier releases left to you. If you set `nodeAgent.leases.disk.containerdSocket` for K3s, you can drop it; on other distributions set `distribution`.
- **Images are built once more.** The node profile now holds the format version of the images instead of the version of Kybernate, so that later updates keep the images. Images of earlier releases do not match and are deleted.
- **Model names with the namespace.** Clients can keep using the names alone, as long as `gateway.shortNames` allows their namespace, which it does by default.

### Upgrading from 0.1.0

**Hand the CRD over to the release.** Release 0.1.0 installed the CRD from the chart's `crds/` directory, which Helm never upgrades. Later releases manage it as a regular chart resource. Hand the existing CRD over to the Helm release once, before the upgrade:

```bash
kubectl annotate crd gpunodes.kybernate.io \
  meta.helm.sh/release-name=kybernate meta.helm.sh/release-namespace=kybernate-system --overwrite
kubectl label crd gpunodes.kybernate.io app.kubernetes.io/managed-by=Helm --overwrite
```

Without this step, the upgrade fails because the CRD exists but does not belong to the release.

**Switch from the NVIDIA device plugin to Kybernate.** From 0.2.0 on, Kybernate offers the GPUs itself, see [How reservations are enforced](#4-how-reservations-are-enforced).

1. Remove the RuntimeClass `nvidia` from your GPU workloads. They get their GPUs through CDI now. The admission policy rejects new pods that still use it. Pods already running are not affected.
2. Upgrade Kybernate.
3. Remove the NVIDIA device plugin. With K3s:

   ```bash
   kubectl -n kube-system delete helmchart nvidia-device-plugin
   ```

   Until then, the node agent does not register its device plugin and the GPUs stay with the NVIDIA device plugin. Pods already running keep their GPUs during the switch.
4. Check that every GPU node offers its GPUs again, as in [Check](#2-check).

To stay with the NVIDIA device plugin instead, see [Keeping the NVIDIA device plugin](#keeping-the-nvidia-device-plugin).

## Uninstall

```bash
helm uninstall kybernate --namespace kybernate-system
```

With the Helm controller of K3s or RKE2: `kubectl -n kube-system delete helmchart kybernate`.

The CRD and the `GPUNode` resources stay, including the reservations, because the CRD carries the annotation `helm.sh/resource-policy: keep`. Install with `crds.keep=false` to remove it with the chart. To remove it by hand:

```bash
kubectl delete crd gpunodes.kybernate.io
```

Without Kybernate, no device plugin offers `nvidia.com/gpu` anymore. To keep running GPU pods, install the NVIDIA device plugin, for example through [NVIDIA's Helm chart](https://github.com/NVIDIA/k8s-device-plugin).
