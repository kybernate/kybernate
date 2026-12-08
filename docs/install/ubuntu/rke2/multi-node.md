# Ubuntu LTS + RKE2: multi node

A highly available RKE2 cluster with embedded etcd. **Servers are hybrid nodes:** they run the control plane, are etcd members and accept workloads. RKE2 does not taint servers by default. Further nodes can join as **agents**, which only run workloads, for example GPU nodes that should not hold etcd.

Nodes join through the **IP address** of an existing server. No virtual IP, no load balancer and no DNS name is required.

## Requirements

- An **odd number of servers, at least three**. Three servers keep etcd quorum when one fails, five tolerate two failures. Any number of agents.
- Every node is prepared with the [Ubuntu host prerequisites](../host-basis.md), whether it has GPUs or not, and has `iptables` installed, see the [single-node guide](single-node.md#requirements).
- Unique node names and synchronised clocks, for example with the default `systemd-timesyncd`. If two hosts share a hostname, set `node-name` in their configuration.
- The nodes reach each other on these ports:

| Port | Purpose |
| --- | --- |
| 9345/tcp | RKE2 supervisor, for joining nodes |
| 6443/tcp | Kubernetes API |
| 2379–2381/tcp | etcd, between servers |
| 10250/tcp | kubelet |
| 8472/udp | Canal VXLAN |
| 30000–32767/tcp | NodePorts |

If a node has several network interfaces, set `node-ip` in its configuration, so that RKE2 uses the cluster network.

## 1. First server

On the first node, write the configuration and start RKE2:

```bash
sudo mkdir -p /etc/rancher/rke2
sudo tee /etc/rancher/rke2/config.yaml >/dev/null <<EOF
node-ip: <IP address of this node>
node-label:
  - nvidia.com/gpu.present=true    # only on GPU nodes
EOF
curl -sfL https://get.rke2.io | sudo sh -
sudo systemctl enable --now rke2-server.service
```

Note the join token:

```bash
sudo cat /var/lib/rancher/rke2/server/node-token
```

## 2. Further servers

On every further server, point the configuration to the first server and start RKE2 the same way:

```bash
sudo mkdir -p /etc/rancher/rke2
sudo tee /etc/rancher/rke2/config.yaml >/dev/null <<EOF
server: https://<IP address of server 1>:9345
token: <token from server 1>
node-ip: <IP address of this node>
node-label:
  - nvidia.com/gpu.present=true    # only on GPU nodes
EOF
curl -sfL https://get.rke2.io | sudo sh -
sudo systemctl enable --now rke2-server.service
```

Join one server at a time and wait until it is `Ready` before you add the next. Instead of `token`, `token-file` can name a file with the token.

After joining, every node knows all servers and spreads its connections over them. If server 1 is down later, the cluster keeps running, and new nodes join through any other server.

## 3. Agents

On every agent, use the same configuration as for a further server and install RKE2 as agent:

```bash
curl -sfL https://get.rke2.io | sudo INSTALL_RKE2_TYPE=agent sh -
sudo systemctl enable --now rke2-agent.service
```

## 4. Check the cluster

Set up `kubectl` on any server, as in the [single-node guide](single-node.md#1-install-rke2), then check:

```bash
kubectl get nodes -o wide
kubectl get nodes -l node-role.kubernetes.io/etcd=true
kubectl describe nodes | grep -E '^Name:|^Taints:'
kubectl get pods -n kube-system
```

Every server is `Ready` and has the roles `control-plane` and `etcd`, agents have no role. No node carries a taint. Every pod in `kube-system` is `Running` or `Completed`.

## 5. GPUs

On **every GPU node**, check the NVIDIA runtime and the CDI devices as in [step 2 of the single-node guide](single-node.md#2-check-the-nvidia-runtime-and-cdi), and that the node carries the label `nvidia.com/gpu.present=true`.

Do not install the NVIDIA device plugin or the NVIDIA GPU Operator. Kybernate brings its own device plugin and offers the GPUs of every labelled node, see [Installing Kybernate](../../kybernate.md), which also tests a GPU pod per node.

## 6. Check pod networking across nodes

As in [step 5 of the K3s multi-node guide](../k3s/multi-node.md#5-check-pod-networking-across-nodes): a test server per node, each called from a client pod. Every node's pod answers with its hostname.

## 7. Check failover

Stop RKE2 on one server and check the cluster from another server:

```bash
# on one server
sudo systemctl stop rke2-server

# on another server
kubectl get nodes
```

The API stays reachable. After about a minute, the stopped node becomes `NotReady`. Pods on it keep running. Start it again with `sudo systemctl start rke2-server`.

## 8. etcd snapshots

RKE2 takes etcd snapshots automatically: every 12 hours, keeping the last 5, stored in `/var/lib/rancher/rke2/server/db/snapshots` on each server.

```bash
sudo rke2 etcd-snapshot ls
sudo rke2 etcd-snapshot save
```

Copy the snapshots to storage outside the cluster, or let RKE2 upload them to S3-compatible storage with the `etcd-s3` options.

## 9. Host inventory

On every node, extend the host inventory as in [step 4 of the single-node guide](single-node.md#4-extend-the-host-inventory).

## Pod Security and the CIS profile

Without a profile, RKE2 admits every pod; Pod Security Admission enforces `privileged` by default. With `profile: cis` in the configuration of every node, RKE2 hardens the cluster for the CIS benchmark, and Pod Security enforces `restricted` in every namespace that does not say otherwise.

Kybernate's node agent needs the host's PID namespace, `SYS_PTRACE` and host paths, which `restricted` and `baseline` forbid. Before you install Kybernate on a cluster with the CIS profile, create its namespace with the level `privileged`:

```bash
kubectl create namespace kybernate-system
kubectl label namespace kybernate-system pod-security.kubernetes.io/enforce=privileged
```

The namespaces of your models need the level their pods require. An inference server that runs as root needs `baseline`; one that mounts host paths, for example for the weights, needs `privileged`. The pods Kybernate's gateway creates add nothing Pod Security checks: the GPUs and the mounts of a launch job are added by the node agent through NRI, after admission.

The CIS profile needs kernel parameters on every node and the user `etcd` on every server. Set them up before you add `profile: cis` to `/etc/rancher/rke2/config.yaml` and restart RKE2, one node at a time:

```bash
sudo cp /usr/local/share/rke2/rke2-cis-sysctl.conf /etc/sysctl.d/60-rke2-cis.conf
sudo systemctl restart systemd-sysctl
sudo useradd -r -c "etcd user" -s /sbin/nologin -M etcd -U    # on servers
echo "profile: cis" | sudo tee -a /etc/rancher/rke2/config.yaml
sudo systemctl restart rke2-server                             # rke2-agent on agents
```

Among the kernel parameters is `kernel.panic_on_oops=1`: a node restarts after a kernel oops instead of running on. Further hardening steps are in the [RKE2 hardening guide](https://docs.rke2.io/security/hardening_guide).

## 10. Checklist

- [ ] All servers are `Ready` with the roles `control-plane` and `etcd`, agents are `Ready`, no node has a taint.
- [ ] Every pod in `kube-system` is `Running` or `Completed`.
- [ ] On every GPU node, `nvidia-ctk cdi list` shows every GPU, and the node carries the label `nvidia.com/gpu.present=true`.
- [ ] No NVIDIA device plugin is installed.
- [ ] HTTP between pods on different nodes works.
- [ ] With one server stopped, the API stays reachable.
- [ ] `sudo rke2 etcd-snapshot ls` works.
- [ ] With the CIS profile, the namespace `kybernate-system` carries `pod-security.kubernetes.io/enforce=privileged`.
- [ ] Every node has an up-to-date host inventory.

## Next step

Set up containerd for Kybernate on every GPU node, the RKE2 section of [containerd for Kybernate](../../containerd.md), then install Kybernate with `distribution: rke2`: [Installing Kybernate](../../kybernate.md).

## Updates

Update **one node at a time**, so etcd keeps its quorum:

```bash
kubectl drain <node-name> --ignore-daemonsets --delete-emptydir-data
```

Then, on that node:

1. Update the host: `sudo apt update && sudo apt full-upgrade -y`. Switch the driver branch if needed, see the [host prerequisites](../host-basis.md#updates).
2. Update RKE2 by running the install command again, then restart `rke2-server` or `rke2-agent`.
3. Reboot if the kernel or the driver changed.
4. Update the host inventory.

Afterwards:

```bash
kubectl uncordon <node-name>
```

Wait until the node is `Ready` before you continue with the next one.

## Uninstall

On every node:

```bash
sudo /usr/local/bin/rke2-uninstall.sh
```
