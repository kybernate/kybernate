# Ubuntu LTS + RKE2: single node

A single RKE2 server that is control plane, etcd member and worker at the same time. RKE2 always runs embedded etcd, so the node can later grow into a [multi-node cluster](multi-node.md) without migration.

RKE2 ships containerd, runc, the Canal CNI, CoreDNS, the Traefik ingress controller and the metrics server. It does not ship `iptables`, which the `portmap` plugin of Canal needs on the host for pods with host ports, such as Traefik.

## Requirements

- The node is prepared with the [Ubuntu host prerequisites](../host-basis.md).
- `iptables` is installed. Ubuntu Server usually has it; a minimal installation may not:

  ```bash
  command -v iptables || sudo apt install -y iptables
  ```

  Without it, pods with host ports never start, and every attempt uses up an IP address of the node until none are left.

## 1. Install RKE2

Write the configuration first. The label marks the node as GPU node for Kybernate's node agent:

```bash
sudo mkdir -p /etc/rancher/rke2
sudo tee /etc/rancher/rke2/config.yaml >/dev/null <<EOF
node-label:
  - nvidia.com/gpu.present=true
EOF
```

Install the latest stable release and start it:

```bash
curl -sfL https://get.rke2.io | sudo sh -
sudo systemctl enable --now rke2-server.service
```

The first start takes a few minutes. The join token is written to `/var/lib/rancher/rke2/server/node-token`. Keep it if you plan to add more nodes later.

RKE2 puts `kubectl` into `/var/lib/rancher/rke2/bin` and its kubeconfig into `/etc/rancher/rke2/rke2.yaml`. Use `kubectl` as a regular user:

```bash
mkdir -p ~/.kube
sudo cp /etc/rancher/rke2/rke2.yaml ~/.kube/config
sudo chown "$(id -u):$(id -g)" ~/.kube/config
chmod 600 ~/.kube/config
export PATH="$PATH:/var/lib/rancher/rke2/bin"
kubectl get nodes -o wide
```

To use `kubectl` from another machine, copy `~/.kube/config` there and replace `127.0.0.1` with the node's IP address.

## 2. Check the NVIDIA runtime and CDI

RKE2 detects the NVIDIA Container Toolkit when it starts, adds the runtime `nvidia` to its containerd configuration and creates the RuntimeClasses `nvidia` and `nvidia-experimental`:

```bash
sudo grep -n 'nvidia' /var/lib/rancher/rke2/agent/etc/containerd/config.toml
kubectl get runtimeclass
```

If the runtime is missing, the toolkit was probably installed after RKE2. Restart RKE2 with `sudo systemctl restart rke2-server`.

The RuntimeClass `nvidia` is only used by Kybernate's node agent, which reads all GPUs of the node. Regular GPU pods do not need it: they get their GPUs as CDI devices, which the containerd 2 shipped by RKE2 supports out of the box. Check the CDI devices as in the [host prerequisites](../host-basis.md#3-nvidia-container-toolkit):

```bash
nvidia-ctk cdi list
```

Do not make the NVIDIA runtime containerd's default runtime. Every container would then run through it, and images that set `NVIDIA_VISIBLE_DEVICES=all`, as the CUDA images do, would see every GPU of the node.

## 3. The GPU node

The label from step 1 lets Kybernate's node agent run on the node:

```bash
kubectl get nodes -L nvidia.com/gpu.present
```

Do not install the NVIDIA device plugin or the NVIDIA GPU Operator. Kybernate brings its own device plugin, which offers the GPUs as `nvidia.com/gpu` and keeps reserved GPUs away from regular pods. Until Kybernate is installed, the node offers no `nvidia.com/gpu`, and GPU pods stay pending.

## 4. Extend the host inventory

Add the RKE2 components to the inventory from the host prerequisites:

```bash
sudo tee -a /etc/kybernate/host-inventory.yaml >/dev/null <<EOF
kubernetes_distribution: "rke2"
rke2: "$(rke2 --version | head -1)"
containerd: "$(sudo /var/lib/rancher/rke2/bin/ctr --address /run/k3s/containerd/containerd.sock version | awk '/^Server:/{s=1} s && /Version:/{print $2; exit}')"
runc: "$(sudo /var/lib/rancher/rke2/bin/runc --version | head -1)"
EOF
cat /etc/kybernate/host-inventory.yaml
```

## 5. Checklist

- [ ] `kubectl get nodes` shows the node as `Ready`, with the roles `control-plane` and `etcd`.
- [ ] `sudo rke2 etcd-snapshot ls` works.
- [ ] `iptables` is installed, and every pod in `kube-system` is `Running` or `Completed`.
- [ ] The containerd configuration of RKE2 contains the runtime `nvidia`, and the RuntimeClass `nvidia` exists.
- [ ] `nvidia-ctk cdi list` shows every GPU.
- [ ] The node carries the label `nvidia.com/gpu.present=true`.
- [ ] No NVIDIA device plugin is installed.
- [ ] The host inventory contains the RKE2 entries.

## Next step

Set up containerd for Kybernate, the RKE2 section of [containerd for Kybernate](../../containerd.md), then the cluster is ready for Kybernate: [Installing Kybernate](../../kybernate.md) with `distribution: rke2`. With the CIS profile, see [Pod Security](multi-node.md#pod-security-and-the-cis-profile) first.

## Paths used by Kybernate

| What | Path |
| --- | --- |
| containerd configuration (generated) | `/var/lib/rancher/rke2/agent/etc/containerd/config.toml` |
| containerd drop-in directory | `/var/lib/rancher/rke2/agent/etc/containerd/config-v3.toml.d/` |
| containerd socket | `/run/k3s/containerd/containerd.sock` |
| runc shipped by RKE2 | `/var/lib/rancher/rke2/bin/runc` |
| kubelet directory | `/var/lib/kubelet` |

## Updates

**RKE2:** Run the install command from step 1 again and restart `rke2-server`. It upgrades RKE2 to the latest stable release and keeps the configuration. Afterwards update the host inventory.

**Host:** Driver, Container Toolkit and CRIU are updated as described in the [host prerequisites](../host-basis.md#updates).

## Uninstall

```bash
sudo /usr/local/bin/rke2-uninstall.sh
```
