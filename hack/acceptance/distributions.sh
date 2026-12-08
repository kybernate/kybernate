# shellcheck shell=bash disable=SC2034
# Paths of the Kubernetes distributions on a node, for the acceptance
# scripts. Source it and call distribution_paths <distribution>; without a
# distribution it is detected from the files on the node.
#
# Sets:
#   DIST              the distribution
#   CONTAINERD_CONFIG containerd's main configuration
#   CONTAINERD_DROPINS directory of configuration files containerd imports
#   CONTAINERD_SOCKET containerd's socket
#   RUNC              the runc the distribution runs containers with
#   KUBELET_DIR       the kubelet's directory
#
# The paths of k0s and microk8s follow their documentation and are not
# tested yet.

detect_distribution() {
	if [[ -d /var/lib/rancher/k3s ]]; then echo k3s
	elif [[ -d /var/lib/rancher/rke2 ]]; then echo rke2
	elif [[ -d /var/lib/k0s ]]; then echo k0s
	elif [[ -d /snap/microk8s ]]; then echo microk8s
	elif [[ -f /etc/containerd/config.toml ]]; then echo kubeadm
	else return 1
	fi
}

distribution_paths() {
	DIST=${1:-$(detect_distribution)} || { echo "cannot detect the Kubernetes distribution, pass it" >&2; return 1; }
	KUBELET_DIR=/var/lib/kubelet
	CONTAINERD_DROPINS=
	case $DIST in
	k3s)
		CONTAINERD_CONFIG=/var/lib/rancher/k3s/agent/etc/containerd/config.toml
		CONTAINERD_SOCKET=/run/k3s/containerd/containerd.sock
		RUNC=/var/lib/rancher/k3s/data/current/bin/runc ;;
	rke2)
		CONTAINERD_CONFIG=/var/lib/rancher/rke2/agent/etc/containerd/config.toml
		CONTAINERD_DROPINS=/var/lib/rancher/rke2/agent/etc/containerd/config-v3.toml.d
		CONTAINERD_SOCKET=/run/k3s/containerd/containerd.sock
		RUNC=/var/lib/rancher/rke2/bin/runc ;;
	kubeadm)
		CONTAINERD_CONFIG=/etc/containerd/config.toml
		CONTAINERD_DROPINS=/etc/containerd/conf.d
		CONTAINERD_SOCKET=/run/containerd/containerd.sock
		RUNC=$(command -v runc || echo /usr/local/sbin/runc) ;;
	k0s)
		CONTAINERD_CONFIG=/run/k0s/containerd-cri.toml
		CONTAINERD_SOCKET=/run/k0s/containerd.sock
		RUNC=/var/lib/k0s/bin/runc
		KUBELET_DIR=/var/lib/k0s/kubelet ;;
	microk8s)
		CONTAINERD_CONFIG=/var/snap/microk8s/current/args/containerd-template.toml
		CONTAINERD_SOCKET=/var/snap/microk8s/common/run/containerd.sock
		RUNC=/snap/microk8s/current/bin/runc
		KUBELET_DIR=/var/snap/microk8s/common/var/lib/kubelet ;;
	*)
		echo "unknown distribution $DIST; use k3s, rke2, kubeadm, k0s or microk8s" >&2
		return 1 ;;
	esac
}
