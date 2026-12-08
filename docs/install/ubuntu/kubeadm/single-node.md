# Ubuntu LTS + Kubernetes (kubeadm): single node

Upstream Kubernetes, set up with kubeadm: a single node that is control plane, etcd member and worker at the same time. It can later grow into a [multi-node cluster](multi-node.md).

kubeadm ships nothing but Kubernetes itself. containerd, runc and the CNI plugins come from the host, the pod network from an add-on, here Calico.

## Requirements

- The node is prepared with the [Ubuntu host prerequisites](../host-basis.md).

## 1. containerd

Install containerd, runc and the CNI plugins from the Ubuntu archive:

```bash
sudo apt install -y containerd runc containernetworking-plugins
```

If Docker runs on the node, it brought its own containerd, the package `containerd.io` from Docker's repository. Use that one instead: it conflicts with the package `containerd` of the archive, and both Docker and Kubernetes can share it. Install only `containernetworking-plugins` then.

Write containerd's configuration with the CRI plugin, the systemd cgroup driver and both directories of CNI plugins. Docker's default configuration turns the CRI plugin off; the new one turns it on and leaves Docker's containers alone:

```bash
sudo mkdir -p /etc/containerd/conf.d
containerd config default \
  | sed -e "s/SystemdCgroup = false/SystemdCgroup = true/" \
        -e "s|bin_dirs = \['/opt/cni/bin'\]|bin_dirs = ['/opt/cni/bin', '/usr/lib/cni']|" \
  | sudo tee /etc/containerd/config.toml >/dev/null
```

The configuration imports every file of `/etc/containerd/conf.d`. Add the NVIDIA runtime there:

```bash
sudo nvidia-ctk runtime configure --runtime=containerd --drop-in-config=/etc/containerd/conf.d/99-nvidia.toml
sudo systemctl restart containerd
```

containerd 2 has NRI and CDI turned on by default.

## 2. Kernel settings

```bash
printf "overlay\nbr_netfilter\n" | sudo tee /etc/modules-load.d/kubernetes.conf
sudo modprobe overlay
sudo modprobe br_netfilter
printf "net.ipv4.ip_forward = 1\nnet.bridge.bridge-nf-call-iptables = 1\nnet.bridge.bridge-nf-call-ip6tables = 1\n" \
  | sudo tee /etc/sysctl.d/90-kubernetes.conf
sudo sysctl --system
```

## 3. kubeadm, kubelet and kubectl

From the Kubernetes package repository, in the latest minor release:

```bash
minor=$(curl -fsSL https://dl.k8s.io/release/stable.txt | sed -E 's/^(v[0-9]+\.[0-9]+).*/\1/')
sudo install -d -m 0755 /etc/apt/keyrings
curl -fsSL "https://pkgs.k8s.io/core:/stable:/$minor/deb/Release.key" \
  | sudo gpg --dearmor -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg
echo "deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://pkgs.k8s.io/core:/stable:/$minor/deb/ /" \
  | sudo tee /etc/apt/sources.list.d/kubernetes.list
sudo apt update
sudo apt install -y kubelet kubeadm kubectl
```

The Kubernetes documentation suggests `apt-mark hold` for these packages. Do not hold them, as with every other component: update Kubernetes on purpose, see [Updates](#updates). Each minor release has its own repository; a new minor release needs the repository line changed.

## 4. Initialise the cluster

```bash
sudo tee /root/kubeadm-init.yaml >/dev/null <<EOF
apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
nodeRegistration:
  criSocket: unix:///run/containerd/containerd.sock
  taints: []
  kubeletExtraArgs:
    - name: node-labels
      value: nvidia.com/gpu.present=true
---
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
controlPlaneEndpoint: "<IP address of this node>:6443"
networking:
  podSubnet: 10.42.0.0/16
---
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
cgroupDriver: systemd
failSwapOn: false
memorySwap:
  swapBehavior: NoSwap
EOF
sudo kubeadm init --config /root/kubeadm-init.yaml --upload-certs
```

- `taints: []` lets the control plane node run workloads.
- The label marks the node as GPU node for Kybernate's node agent.
- `failSwapOn: false` with `NoSwap` lets the kubelet run on hosts with swap, without giving swap to pods. Turn swap off instead if you prefer.
- `controlPlaneEndpoint` lets more control plane nodes join later.

Use `kubectl` as a regular user:

```bash
mkdir -p ~/.kube
sudo cp /etc/kubernetes/admin.conf ~/.kube/config
sudo chown "$(id -u):$(id -g)" ~/.kube/config
kubectl get nodes
```

## 5. Pod network

Install Calico, which also enforces NetworkPolicies, in its latest release:

```bash
tag=$(curl -sI https://github.com/projectcalico/calico/releases/latest | sed -n 's|^location: .*/tag/\(v[0-9.]*\).*|\1|ip' | tr -d '\r')
kubectl create -f "https://raw.githubusercontent.com/projectcalico/calico/$tag/manifests/tigera-operator.yaml"
curl -fsSL "https://raw.githubusercontent.com/projectcalico/calico/$tag/manifests/custom-resources.yaml" \
  | sed "s|cidr: 192.168.0.0/16|cidr: 10.42.0.0/16|" | kubectl create -f -
kubectl get nodes -w     # Ready within a minute or two
```

## 6. The NVIDIA RuntimeClass

kubeadm does not create a RuntimeClass for the NVIDIA runtime. Kybernate's node agent uses it to read all GPUs:

```bash
kubectl apply -f - <<'EOF'
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: nvidia
handler: nvidia
EOF
```

Check the CDI devices as in the [host prerequisites](../host-basis.md#3-nvidia-container-toolkit): `nvidia-ctk cdi list`. Do not install the NVIDIA device plugin or the GPU Operator; Kybernate brings its own device plugin.

## 7. Helm

kubeadm has no Helm controller. Install the Helm CLI from its release, checked against its checksum:

```bash
v=$(curl -sI https://github.com/helm/helm/releases/latest | sed -n 's|^location: .*/tag/\(v[0-9.]*\).*|\1|ip' | tr -d '\r')
cd /tmp && curl -fsSLO "https://get.helm.sh/helm-$v-linux-amd64.tar.gz" && curl -fsSLO "https://get.helm.sh/helm-$v-linux-amd64.tar.gz.sha256sum"
sha256sum -c "helm-$v-linux-amd64.tar.gz.sha256sum"
tar xzf "helm-$v-linux-amd64.tar.gz" linux-amd64/helm && sudo install -m 755 linux-amd64/helm /usr/local/bin/helm
```

## 8. Extend the host inventory

```bash
sudo tee -a /etc/kybernate/host-inventory.yaml >/dev/null <<EOF
kubernetes_distribution: "kubeadm"
kubernetes: "$(kubeadm version -o short)"
containerd: "$(containerd --version | awk '{print $3}')"
runc: "$(runc --version | head -1)"
EOF
```

## 9. Checklist

- [ ] `kubectl get nodes` shows the node `Ready` with the role `control-plane`, without taints.
- [ ] Every pod in `kube-system` and `calico-system` is `Running`.
- [ ] `containerd config dump | grep -E "runtimes.(nvidia|runc)"` shows both runtimes.
- [ ] The RuntimeClass `nvidia` exists, and `nvidia-ctk cdi list` shows every GPU.
- [ ] The node carries the label `nvidia.com/gpu.present=true`.
- [ ] No NVIDIA device plugin is installed.
- [ ] The host inventory contains the kubeadm entries.

## Next step

Set up Kybernate's shim, the kubeadm section of [containerd for Kybernate](../../containerd.md), then install Kybernate with `distribution: kubeadm`: [Installing Kybernate](../../kybernate.md).

## Paths used by Kybernate

| What | Path |
| --- | --- |
| containerd configuration | `/etc/containerd/config.toml` |
| containerd drop-in directory | `/etc/containerd/conf.d/` |
| containerd socket | `/run/containerd/containerd.sock` |
| runc | `/usr/sbin/runc` (archive) or `/usr/bin/runc` (Docker's `containerd.io`) |
| kubelet directory | `/var/lib/kubelet` |

## Updates

Kubernetes is updated with kubeadm, one minor release at a time, see [Upgrading kubeadm clusters](https://kubernetes.io/docs/tasks/administer-cluster/kubeadm/kubeadm-upgrade/): point the package repository to the next minor release, update kubeadm, run `sudo kubeadm upgrade apply`, then update kubelet and kubectl. containerd, runc and the CNI plugins come with `sudo apt update && sudo apt full-upgrade`; the host as in the [host prerequisites](../host-basis.md#updates).

## Uninstall

```bash
sudo kubeadm reset -f
sudo rm -rf /etc/cni/net.d ~/.kube
```
