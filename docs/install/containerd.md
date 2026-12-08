# containerd for Kybernate

Kybernate works through containerd on every GPU node. It needs:

| What | Why | Default |
| --- | --- | --- |
| NRI | The node agent leases GPUs to containers when containerd creates them. | on in containerd 2 |
| CDI | The node agent and the device plugin hand GPUs to containers as CDI devices. | on in containerd 2 |
| The runtime handler `kybernate` | Kybernate's shim writes containers to disk and restores them, see the [disk tier](kybernate.md#6-the-disk-tier). The RuntimeClass `kybernate` uses it. | to be added, see below |
| CRIU options for runc | CRIU must handle what inference servers use: unlinked shared memory, connections between processes. | to be added, see below |

The node agent checks the first three on its node and reports the result in the condition `RuntimeReady` of the node's `GPUNode`:

```bash
kubectl get gpunodes -o custom-columns='NODE:.metadata.name,RUNTIME:.status.conditions[?(@.type=="RuntimeReady")].status,MESSAGE:.status.conditions[?(@.type=="RuntimeReady")].message'
```

The chart value `distribution` tells the node agent where containerd, NRI and the kubelet of your Kubernetes distribution are:

| `distribution` | containerd socket | kubelet directory | Tested |
| --- | --- | --- | --- |
| `k3s` (default) | `/run/k3s/containerd/containerd.sock` | `/var/lib/kubelet` | yes |
| `rke2` | `/run/k3s/containerd/containerd.sock` | `/var/lib/kubelet` | yes |
| `kubeadm`, containerd on the host, also kind | `/run/containerd/containerd.sock` | `/var/lib/kubelet` | yes, and in CI on kind |
| `k0s` | `/run/k0s/containerd.sock` | `/var/lib/k0s/kubelet` | with phase 12 |
| `microk8s` | `/var/snap/microk8s/common/run/containerd.sock` | `/var/snap/microk8s/common/var/lib/kubelet` | with phase 13 |

Each path can be set on its own as well, see `values.yaml` of the chart.

## The shim and CRIU

The node agent copies the shim to `/usr/local/bin/containerd-shim-kybernate-v2` when it starts. containerd needs a runtime handler `kybernate` that runs it.

### K3s

K3s generates containerd's configuration. Extend it through a template on every GPU node:

```bash
sudo tee /var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.tmpl >/dev/null <<'EOF'
{{ template "base" . }}

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.kybernate]
  runtime_type = "io.containerd.runc.v2"
  runtime_path = "/usr/local/bin/containerd-shim-kybernate-v2"

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.kybernate.options]
  SystemdCgroup = true
EOF
sudo systemctl restart k3s   # k3s-agent on agent nodes
```

Restarting K3s does not stop running containers. On a cluster, restart one node at a time.

### RKE2

RKE2 generates containerd's configuration as well, and imports every file of the directory `config-v3.toml.d` next to it. Put the runtime handler there on every GPU node:

```bash
sudo mkdir -p /var/lib/rancher/rke2/agent/etc/containerd/config-v3.toml.d
sudo tee /var/lib/rancher/rke2/agent/etc/containerd/config-v3.toml.d/kybernate.toml >/dev/null <<'EOF'
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.kybernate]
  runtime_type = "io.containerd.runc.v2"
  runtime_path = "/usr/local/bin/containerd-shim-kybernate-v2"

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.kybernate.options]
  SystemdCgroup = true
EOF
sudo systemctl restart rke2-server   # rke2-agent on agent nodes
```

Restarting RKE2 does not stop running containers. On a cluster, restart one node at a time. A template `config-v3.toml.tmpl` as for K3s works with RKE2, too.

### kubeadm and other containerd on the host

containerd 2 imports every file of `/etc/containerd/conf.d`, see the [kubeadm guide](ubuntu/kubeadm/single-node.md#1-containerd). Put the runtime handler there on every GPU node:

```bash
sudo tee /etc/containerd/conf.d/kybernate.toml >/dev/null <<'EOF'
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.kybernate]
  runtime_type = "io.containerd.runc.v2"
  runtime_path = "/usr/local/bin/containerd-shim-kybernate-v2"

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.kybernate.options]
  SystemdCgroup = true
EOF
sudo systemctl restart containerd
```

This works the same with the containerd of the Ubuntu archive and with Docker's `containerd.io`. Restarting containerd does not stop running containers. The guides for k0s and MicroK8s follow with their phases of the [roadmap](../../ROADMAP.md).

### CRIU options

On every GPU node:

```bash
sudo tee /etc/criu/runc.conf >/dev/null <<'EOF'
# NCCL deletes its shared-memory files after opening them: dump them up to 128 MiB each.
ghost-limit 134217728
# Semaphores and other unlinked files mapped from /dev/shm.
link-remap
# Connections between the processes of a container, for example between tensor-parallel ranks.
tcp-established
# Connections not yet accepted, for example a health check arriving while the
# workload is written: drop them instead of failing.
skip-in-flight
EOF
```

## Without the disk tier

Without the shim, set the RuntimeClass to runc and turn the disk tier off. Leases and the warm tier keep working:

```yaml
nodeAgent:
  leases:
    runtimeHandler: runc
    disk:
      enabled: false
```
