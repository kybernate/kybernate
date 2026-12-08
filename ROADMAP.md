# Roadmap

Kybernate is built in phases. Each phase ends with documented, reproducible acceptance tests. Installation guides are written for every supported combination of Linux and Kubernetes distribution, always as a single-node and a multi-node variant.

| Phase | Goal | Repository | Status |
| --- | --- | --- | --- |
| 1 | Foundation: Ubuntu LTS and K3s | `kybernate` | done, see [acceptance](docs/acceptance/phase-1.md) |
| 2 | GPU inventory and reservation | `kybernate` | done in `v0.2.0`, see [acceptance](docs/acceptance/phase-2.md) |
| 3 | Minimal dashboard: inventory and reservation | `dashboard` | first release `v0.1.0` |
| 4 | Node agent: GPU leases and the warm tier | `kybernate` | done, see [acceptance](docs/acceptance/phase-4.md) |
| 5 | Cold tier, local model snapshot builds and restores into new pods | `kybernate` | done, see [acceptance](docs/acceptance/phase-5.md) |
| 6 | Single-node model switching from prepared snapshots | `kybernate` | done, see [acceptance](docs/acceptance/phase-6.md) |
| 7 | Cluster scheduling: replicas of a model on several nodes | `kybernate` | done in `v0.7.0`, see [acceptance](docs/acceptance/phase-7.md) |
| 8 | Full dashboard, model readiness at zero replicas, actions and access control | `dashboard`, `kybernate` | done in `v0.8.0`, see [acceptance](docs/acceptance/phase-8.md) |
| 9 | Registry for snapshots between nodes with the same profile, and migration of stateful workloads | `kybernate`, `dashboard` | done in `v0.9.0`, see [acceptance](docs/acceptance/phase-9.md) |
| 10 | RKE2 | `kybernate` | done |
| 11 | Kubernetes vanilla (kubeadm) | `kybernate` | done |
| 12 | k0s | `kybernate` | planned |
| 13 | MicroK8s | `kybernate` | planned |
| 14 | RHEL and related distributions | `kybernate` | planned |

## Phase 1 – Foundation: Ubuntu LTS and K3s

- Latest Ubuntu LTS point release with the highest NVIDIA driver branch from the Ubuntu archive.
- Latest NVIDIA Container Toolkit, CRIU from the CRIU project's PPA, and `cuda-checkpoint` from NVIDIA.
- Only what the Kubernetes distribution does not ship is installed on the host. containerd, runc and CNI come from K3s.
- K3s as a single node and as a multi-node cluster with embedded etcd, where every node is control plane and worker. Nodes join through IP addresses.
- GPU pods run under K3s.
- Guides: [installation overview](docs/install/README.md).

## Phase 2 – GPU inventory and reservation

A service on every GPU node, with an API, that knows each GPU and decides whether it belongs to Kybernate or to regular pods.

- **Inventory per node and GPU:**
  - index, UUID and name
  - PCI bus ID and device ID (the chip)
  - architecture generation: Ampere, Ada Lovelace, Hopper, Blackwell, …
  - compute capability
  - total and used VRAM
  - driver version
  - interconnect to other GPUs: NVLink, NVSwitch, PCIe P2P, PCIe via CPU
  - whether MIG is enabled
- **Reservation:** GPUs are reserved for Kybernate or released for regular pods, declaratively through a custom resource. A plain YAML manifest is enough to configure a node.
- **Enforcement:** Every GPU can be reserved. A GPU allocated to a regular pod through `nvidia.com/gpu` stays with that pod and joins the Kybernate pool only after the pod has ended. Until then the status shows `PendingReservation`. From the moment of the reservation on, the GPU is no longer offered as `nvidia.com/gpu`, so it cannot go to the next regular pod when it is released.
- **Kybernate device plugin:** It offers whole GPUs as `nvidia.com/gpu` and replaces the NVIDIA device plugin.
  - Pods with several GPUs get GPUs connected through NVLink, if available.
  - GPUs with MIG enabled are not offered.
- **Access control:** ClusterRoles for reading the inventory and for changing reservations.
- This service becomes the node agent in phase 4.

## Phase 3 – Minimal dashboard: inventory and reservation

In the new, separate repository [`kybernate/dashboard`](https://github.com/kybernate/dashboard), installed optionally through its own Helm chart.

- Shows every node with its GPUs and their inventory data.
- Reserves GPUs for Kybernate or releases them, by editing the same custom resources as a YAML manifest would.
- Acts with the identity of the signed-in user. Kubernetes RBAC decides what they may change.
- **Sign-in with a Kubernetes bearer token**, like the Kubernetes Dashboard: the user enters a token, for example of a ServiceAccount or from `kubectl create token`. The dashboard server forwards every request with this token to the API server and keeps no credentials of its own.

## Phase 4 – Node agent: GPU leases and the warm tier

Without its own GPU allocation, model switching is impossible. A pod that requests `nvidia.com/gpu` keeps those GPUs allocated as long as it exists, even when its model sleeps and the VRAM is free. So the node agent takes over GPU allocation for Kybernate workloads first.

- **The node agent grows out of the inventory service:**
  - Pods with the RuntimeClass `kybernate` request `kybernate.io/gpu` instead of `nvidia.com/gpu`. The scheduler sees the pool as slots of `kybernate.io/gpu`.
  - The agent hands out an exclusive lease over a full GPU set from the reserved pool, covering all tensor-parallel ranks at once, NVLink-connected if possible.
  - The devices are injected as CDI devices when the container is created, through an NRI plugin in containerd.
  - Isolation per workload: `strict` shows a container only its GPUs, `migratable` every pool GPU so it can move.
- **Warm tier without a shim:** The processes keep running while suspended, so no runtime changes are needed.
  - The agent finds the container's processes through the CRI API and drives `cuda-checkpoint` directly.
  - Suspend moves the VRAM into host RAM and releases the lease.
  - Resume acquires a new lease, for `migratable` workloads if necessary on a different GPU set of the same chip, with UUID remapping.
- **Recovery:** Leases and suspended instances survive restarts and failures of the agent.
- **Dashboard:** It shows which lease each GPU carries and whether an instance is hot or warm.
- **API:** Suspend and resume through `spec.state` of a `GPUWorkload`, one per Kybernate pod.

## Phase 5 – Cold tier and reusable model snapshots

### Runtime integration

- A containerd shim behind the RuntimeClass `kybernate`.
- Spills a warm instance to the node's disk with CRIU and restores it.
  - The shim keeps reporting the container as running, so neither containerd nor the kubelet restart it while its processes are gone.
- `cuda-checkpoint` and CRIU are orchestrated for all tensor-parallel ranks of an instance, one process after the other.
- The node agent calls the checkpoint functions of the CUDA driver directly instead of starting `cuda-checkpoint` for every step.
- Tensor-parallel instances over NVLink or PCIe peer-to-peer. Their ranks share GPU memory through CUDA IPC, which `cuda-checkpoint` checkpoints only in jobs it launched itself (`cuda-checkpoint --launch-job`). Kybernate starts such workloads that way and refuses to suspend one that was started otherwise. Verified on GPUs connected through NVLink and PCIe peer-to-peer; NVSwitch systems are not tested yet.
- The shim uses the runc shipped by the distribution.

### Local build and restore

- A Kybernate build Job warms vLLM with synthetic requests for the configured input and batch sizes. Once the queue and active requests have drained, the builder captures the process tree and CUDA state of all tensor-parallel ranks with CRIU and `cuda-checkpoint`. Kybernate owns the build, snapshot format and restore.
- Produce one immutable generation per supported model revision and GPU/runtime profile. Record quantization, runtime image digest, vLLM version and flags, GPU type, count and topology, tensor parallelism, host runtime versions and file checksums. Publish the verified files on local disk independently of the build pod. The same files can serve restores from disk or from the host page cache.
- A restored instance can wait with its CUDA state in host RAM, without holding a GPU, and resume onto any free GPU set of the same model and topology.
- The node agent enforces RAM and disk budgets on each node.

**Planned acceptance.** Delete the build pod. Restore the same generation twice in succession into fresh K3s pods on the same node. Verify each pod's identity and lease, check the answer to a fixed request and verify the original file checksums after both restores.

## Phase 6 – Model switching on a node

- An OpenAI-compatible proxy keeps a bounded queue per model revision. Requests waiting for that revision share one pending restore. The proxy forwards each request once the replica is ready.
- When B needs A's GPUs, stop routing new work to A and drain its HTTP requests and SSE streams. For stateless inference, terminate the drained replica, release its lease and restore B from its prepared generation. Workloads that need to retain instance state can still suspend and resume through RAM or disk.

**Planned acceptance.** Request B while A is streaming. Verify that A finishes its stream and releases its GPUs, then exercise A → B → A without writing a new checkpoint during either switch. Measure request arrival at the proxy to first token, queue time, restore duration and memory use. Compare a fresh vLLM start with local weights against two restores of the same generation, first from disk with a cold page cache and then with the files resident in RAM. Keep the hardware, model, prompt and engine settings the same.

## Phase 7 – Cluster scheduling

- A `Model` runs on several nodes: the nodes named in its placement, those selected by labels, or every node whose pool has enough GPUs.
- Every node builds its own snapshot of the model. A snapshot restores only on a node with the same GPU chip, CPU features, kernel, driver and runtime; building on each node keeps that out of the way. Snapshots are built ahead of time on every node, or on demand when no node with a snapshot has room.
- For every further replica, the gateway picks the node with the shortest expected time to a ready replica: a standby there, the snapshot in its page cache or on its disk, the starts already queued, and the replicas of other models that must end. Replicas of a model spread over its nodes.
- The standby planner counts the standbys of a model on all its nodes together.
- Rebalancing as the load shifts: new replicas go where they start fastest, idle replicas end and give their GPUs to other models. Cordoned or unready nodes take no new replicas.

**Planned acceptance.** A model with two nodes in its placement gets one replica on each under load, each restored from its node's own snapshot. Both serve requests concurrently with separate GPU leases. Terminating one leaves the other serving, and a new one starts while the load lasts. A cordoned node takes no new replicas.

## Phase 8 – Full dashboard and access control

- A model view in the dashboard: every model with its temperature (hot, warm, cold), its nodes, replicas, standbys, queue and statistics, also at zero replicas.
- **Readiness per node:** the gateway writes for every node how the next replica would start there (from a standby, the page cache, disk or a build) and how long it would take, or why it cannot start there.
- **Actions through the Kubernetes API:** wake a model, end a replica, end idle replicas, build a snapshot on a node, and `minReplicas` for replicas that always run. They are annotations and fields of the `Model`, so RBAC and the audit log of the API server apply.
- Start times per node, for the display and the choice of the node.
- Ready-made ClusterRoles for viewing, editing and administration. Cluster-admin rights are only needed for installation.
- **Further sign-in methods**, in addition to the bearer token:
  - **OIDC:** sign-in through the cluster's identity provider, for example Keycloak or Dex. The API server must trust the same provider. The dashboard then forwards the user's ID token.
  - **Authenticating proxy:** an upstream proxy such as oauth2-proxy signs the user in, and the dashboard acts for them through Kubernetes impersonation.
- Read-only display of resources managed by GitOps tools.

**Planned acceptance.** Scale a model with snapshots on two nodes to zero. The dashboard keeps showing it with the readiness of every node. Wake it through the dashboard and verify that the replica starts on the node shown as fastest. A viewer cannot trigger actions, an editor can.

## Phase 9 – Registry and migration

Every node still builds its own snapshot of a model. A registry makes that a fallback:

- **Node profile:** every node agent describes what a checkpoint depends on, that is the GPU chip, CPU model and flags, the masks containerd puts on a container's `/sys`, the kernel, the driver, CRIU, runc and `cuda-checkpoint`, and publishes a hash of it. Snapshots move only between nodes with the same hash.
- **Snapshots in an OCI registry:** after a build, the node pushes its snapshot of the model. A node with the same profile fetches it instead of building, checks every file against its digest and its profile against the snapshot's, and only then moves it into place. Incomplete or corrupt copies are never used, and a failed fetch falls back to a build. Snapshots of older templates are deleted from the registry.
- **Migration of stateful workloads:** a workload is exported through the registry and continued by a new pod, on the same node or another one with the same profile. A Lease per export decides which single pod continues it, and fences the old one. StatefulSet pods continue the export of their predecessor of the same name.

**Planned acceptance.** Recreate a model with the same template: the node fetches its snapshot from the registry instead of building it and serves requests. A node with another profile builds its own. A corrupt snapshot in the registry is never used, and the node builds instead. Export a stateful workload, continue it in a new pod and check its state; a second pod and the old pod are fenced off. A test cluster without two nodes of the same profile can only verify migration and fetching onto the same node.

## Phases 10 to 13 – More Kubernetes distributions

Each distribution gets its own phase:

- installation guides for Ubuntu LTS as a single node and as a multi node
- integration of the shim into the distribution's containerd
- the distribution's paths for the containerd socket, the kubelet directory and the runc it ships
- the full acceptance tests of phases 2 to 7

The order follows how close each distribution is to the K3s code path.

Since 0.10 the chart value `distribution` holds the paths of each distribution, the node agent reports in the condition `RuntimeReady` whether containerd is set up for Kybernate, and the acceptance scripts take the distribution as a parameter. A new distribution adds its paths there, a section in [containerd for Kybernate](docs/install/containerd.md), its installation guides and a run of all acceptance tests.

### Phase 10 – RKE2

- Same integration path as K3s: embedded containerd, with Kybernate's shim in a drop-in of `config-v3.toml.d`, runc shipped by RKE2. Chart value `distribution: rke2`.
- `iptables` on the host, which RKE2 does not ship and Canal needs for host ports.
- With the CIS profile, Pod Security Admission enforces `restricted`; the namespace `kybernate-system` gets the level `privileged`.
- Multi node with embedded etcd, servers that also run workloads, and agents.

### Phase 11 – Kubernetes vanilla (kubeadm)

- The upstream reference. containerd, runc and the CNI plugins come from the Ubuntu archive; hosts with Docker share Docker's `containerd.io`. Calico as pod network, which enforces NetworkPolicies.
- Control plane as static pods, with stacked etcd for multi node, control plane nodes without taints, and workers.
- Nodes join through the IP address of the first control-plane node. HA endpoint options are linked from the guide.
- No Helm controller and no NVIDIA RuntimeClass: the Helm CLI and the RuntimeClass are part of the guide. Swap stays on with `failSwapOn: false`.

### Phase 12 – k0s

- containerd and runc are shipped and managed by k0s. Kybernate's runtime is added as a drop-in under `/etc/k0s/containerd.d/`.
- Paths: socket `/run/k0s/containerd.sock`, kubelet directory `/var/lib/k0s/kubelet`.
- Controllers run no workloads by default. Multi node uses controllers with `--enable-worker` to get hybrid nodes.

### Phase 13 – MicroK8s

- Installed as a snap. containerd and runc run inside the snap and are configured through `containerd-template.toml`.
- Paths: socket `/var/snap/microk8s/common/run/containerd.sock`, kubelet directory `/var/snap/microk8s/common/var/lib/kubelet`.
- Classic confinement is required, so that the shim, CRIU and `cuda-checkpoint` are reachable from the snap's containerd.
- Multi node with dqlite, which becomes highly available automatically from three nodes on.

## Phase 14 – RHEL and related distributions

RHEL and compatible distributions such as Rocky Linux and AlmaLinux, in their current major release.

- Host prerequisites for the RHEL family:
  - NVIDIA driver from the RHEL-compatible sources
  - NVIDIA Container Toolkit
  - CRIU in a current release
  - `cuda-checkpoint`
- **SELinux in enforcing mode:** policies and labels for the shim, CRIU and runc, including restoring the SELinux labels of containers.
- **Guides:** for every Kubernetes distribution that is supported on the RHEL family, as a single node and as a multi node.
  - RKE2 and K3s come first, because they ship SELinux packages.
  - MicroK8s is not a target on RHEL.
  - kubeadm is supported with containerd only. CRI-O stays under evaluation.
- **Runtime profile:** It includes the operating system and kernel. A checkpoint does not move between an Ubuntu node and a RHEL node.

## Under evaluation

- **Dashboard as a Headlamp plugin:** [Headlamp](https://headlamp.dev), a Kubernetes web UI under the Kubernetes SIG UI, already handles sign-in and RBAC. The GPU views could be offered as a Headlamp plugin in addition to the standalone dashboard.

- **MIG:** A MIG partition could become the unit of a Kybernate pool, so that small models are switched on a share of a large GPU with hardware isolation. A prerequisite is a test on MIG hardware showing that `cuda-checkpoint` checkpoints a process on a MIG partition and restores it on another partition with the same profile. Then the reservation, the inventory and the device plugin would handle MIG devices. Time-slicing and MPS are not planned: they share a GPU without isolating its memory, which works against exclusive GPU leases.

- **CRI-O and OpenShift:** The warm tier works without changes to the runtime. The cold tier needs a different integration path than the containerd shim.
- **NCCL with the cuMem API:** NCCL allocates the buffers it shares between ranks through the cuMem API by default. `cuda-checkpoint` does not yet support memory shared through `cuMemExportToShareableHandle()`, so Kybernate requires `NCCL_CUMEM_ENABLE=0` for tensor-parallel workloads. This also turns off NCCL features that need the cuMem API, such as NVLS on NVSwitch systems. NVIDIA plans the support for a later driver release, without changes to `cuda-checkpoint` itself. Then the node agent recognizes the capability from the driver version of the node's runtime profile, and the restriction falls away on such nodes.
- **CRIU's own CUDA plugin:** It gained GPU device mapping on restore in CRIU 4.3. It could replace parts of the orchestration that Kybernate does itself today.
