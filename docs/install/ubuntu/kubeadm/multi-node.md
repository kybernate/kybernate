# Ubuntu LTS + Kubernetes (kubeadm): multi node

A highly available cluster set up with kubeadm, with stacked etcd: every control plane node runs an etcd member. **Control plane nodes are hybrid nodes** without taints, so they run workloads as well. Further nodes join as **workers**.

Nodes join through the **IP address** of the first control plane node, its `controlPlaneEndpoint`. No virtual IP and no load balancer is required. Without one, nodes and `kubectl` talk to the first control plane node's address: when that node is down, the cluster keeps running, but joining and `kubectl` against that address wait for it. A virtual IP or load balancer in front of all control plane nodes removes that, see [Options for highly available topology](https://kubernetes.io/docs/setup/production-environment/tools/kubeadm/ha-topology/).

## Requirements

- An **odd number of control plane nodes, at least three**. Any number of workers.
- Every node is prepared with the [Ubuntu host prerequisites](../host-basis.md) and steps 1 to 3 of the [single-node guide](single-node.md): containerd, kernel settings, kubeadm, kubelet and kubectl.
- Unique node names. If two hosts share a hostname, set `nodeRegistration.name`.
- The nodes reach each other on these ports:

| Port | Purpose |
| --- | --- |
| 6443/tcp | Kubernetes API |
| 2379–2380/tcp | etcd, between control plane nodes |
| 10250/tcp | kubelet |
| 4789/udp | Calico VXLAN |
| 5473/tcp | Calico Typha |
| 30000–32767/tcp | NodePorts |

## 1. First control plane node

Initialise the cluster as in [step 4 of the single-node guide](single-node.md#4-initialise-the-cluster), with the IP address of this node as `controlPlaneEndpoint`. If a node has several network interfaces, add `node-ip` to `kubeletExtraArgs` and `localAPIEndpoint.advertiseAddress` to the InitConfiguration. Then install Calico as in [step 5](single-node.md#5-pod-network).

## 2. Join tokens

On the first node, print a join command and upload the certificates of the control plane, valid for two hours:

```bash
sudo kubeadm token create --print-join-command
sudo kubeadm init phase upload-certs --upload-certs
```

The first line gives the token and the hash of the CA, the second the certificate key.

## 3. Further control plane nodes

On every further control plane node, one at a time:

```bash
sudo tee /root/kubeadm-join.yaml >/dev/null <<EOF
apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
discovery:
  bootstrapToken:
    apiServerEndpoint: <IP address of the first node>:6443
    token: <token>
    caCertHashes: ["<sha256:hash>"]
nodeRegistration:
  criSocket: unix:///run/containerd/containerd.sock
  taints: []
  kubeletExtraArgs:
    - name: node-labels
      value: nvidia.com/gpu.present=true    # only on GPU nodes
controlPlane:
  certificateKey: <certificate key>
EOF
sudo kubeadm join --config /root/kubeadm-join.yaml
```

The KubeletConfiguration of the cluster, with `failSwapOn: false`, applies to every node that joins.

## 4. Workers

The same configuration without the section `controlPlane`.

## 5. Check the cluster

```bash
kubectl get nodes -o wide
kubectl describe nodes | grep -E '^Name:|^Taints:'
kubectl get pods -A
```

Every node is `Ready`, control plane nodes have the role `control-plane`, no node carries a taint, and every pod is `Running`.

## 6. GPUs

On every GPU node, check the NVIDIA runtime and the CDI devices as in [step 6 of the single-node guide](single-node.md#6-the-nvidia-runtimeclass); the RuntimeClass `nvidia` is created once for the cluster. Do not install the NVIDIA device plugin or the GPU Operator.

## 7. Check pod networking and failover

As in steps 5 and 6 of the [K3s multi-node guide](../k3s/multi-node.md#5-check-pod-networking-across-nodes): a test server per node, each called from a client pod; then stop the kubelet and containerd on a control plane node other than the first, and check that the API of the others stays reachable.

## 8. etcd backups

kubeadm takes no etcd snapshots by itself. Take them with `etcdctl` from the etcd pod of a control plane node, for example by a cron job, and copy them off the cluster:

```bash
sudo crictl exec $(sudo crictl ps --name etcd -q) etcdctl \
  --cacert /etc/kubernetes/pki/etcd/ca.crt --cert /etc/kubernetes/pki/etcd/server.crt --key /etc/kubernetes/pki/etcd/server.key \
  snapshot save /var/lib/etcd/snapshot.db
```

## 9. Host inventory

On every node, extend the host inventory as in [step 8 of the single-node guide](single-node.md#8-extend-the-host-inventory).

## 10. Checklist

- [ ] All nodes are `Ready`, the control plane nodes with the role `control-plane`, no node has a taint.
- [ ] Every pod in `kube-system` and `calico-system` is `Running`.
- [ ] On every GPU node, the NVIDIA runtime is configured and `nvidia-ctk cdi list` shows every GPU; the node carries the label `nvidia.com/gpu.present=true`.
- [ ] The RuntimeClass `nvidia` exists. No NVIDIA device plugin is installed.
- [ ] HTTP between pods on different nodes works.
- [ ] With one control plane node stopped, the API of the others stays reachable.
- [ ] Every node has an up-to-date host inventory.

## Next step

Set up Kybernate's shim on every GPU node, the kubeadm section of [containerd for Kybernate](../../containerd.md), then install Kybernate with `distribution: kubeadm`: [Installing Kybernate](../../kybernate.md).

## Updates

Update one node at a time, control plane nodes first, as described in [Upgrading kubeadm clusters](https://kubernetes.io/docs/tasks/administer-cluster/kubeadm/kubeadm-upgrade/). Drain each node before, uncordon it after, and update the host inventory.

## Uninstall

On every node:

```bash
sudo kubeadm reset -f
sudo rm -rf /etc/cni/net.d ~/.kube
```
