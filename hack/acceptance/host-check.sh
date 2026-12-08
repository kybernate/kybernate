#!/usr/bin/env bash
# Acceptance checks for one GPU node prepared with the Ubuntu host
# prerequisites and a Kubernetes distribution (phase 1). Read only: nothing
# is changed.
#
#   sudo hack/acceptance/host-check.sh [k3s|rke2|kubeadm|k0s|microk8s]
#
# Without an argument the distribution is detected.
# Prints one line per check and exits non-zero if a check failed.
set -uo pipefail

pass=0 fail=0 warn=0
ok()   { printf 'PASS  %s\n' "$1"; pass=$((pass + 1)); }
bad()  { printf 'FAIL  %s\n' "$1"; fail=$((fail + 1)); }
note() { printf 'WARN  %s\n' "$1"; warn=$((warn + 1)); }
check() { # check <description> <command...>
	local desc=$1; shift
	if "$@" >/dev/null 2>&1; then ok "$desc"; else bad "$desc"; fi
}

. "$(dirname "$0")/distributions.sh"
distribution_paths "${1:-}" || exit 2

if [[ $EUID -ne 0 ]]; then
	echo "run as root: sudo $0" >&2
	exit 2
fi

# --- Operating system -------------------------------------------------------
. /etc/os-release
if [[ "$ID" == ubuntu && "$VERSION" == *LTS* ]]; then ok "Ubuntu LTS: $VERSION"; else bad "Ubuntu LTS expected, found $PRETTY_NAME"; fi
held=$(apt-mark showhold)
if [[ -z "$held" ]]; then ok "no package is held (nothing pinned)"; else bad "held packages: $(echo "$held" | tr '\n' ' ')"; fi

# --- Driver -----------------------------------------------------------------
if gpus=$(nvidia-smi --query-gpu=uuid,persistence_mode --format=csv,noheader 2>/dev/null) && [[ -n "$gpus" ]]; then
	ok "nvidia-smi lists $(wc -l <<<"$gpus") GPU(s), driver $(nvidia-smi --query-gpu=driver_version --format=csv,noheader | head -1)"
	if grep -qv 'Enabled' <<<"$(cut -d, -f2 <<<"$gpus")"; then bad "persistence mode is not enabled on every GPU"; else ok "persistence mode enabled on every GPU"; fi
else
	bad "nvidia-smi lists no GPU"
	gpus=""
fi
if lsmod | grep -q '^nouveau'; then bad "nouveau is loaded"; else ok "nouveau is not loaded"; fi

# --- Container Toolkit and CDI ----------------------------------------------
check "nvidia-ctk works ($(nvidia-ctk --version 2>/dev/null | head -1))" nvidia-ctk --version
check "nvidia-cdi-refresh.path is enabled" systemctl is-enabled nvidia-cdi-refresh.path
cdi=$(nvidia-ctk cdi list 2>/dev/null)
missing=0
while IFS=, read -r uuid _; do
	[[ -z "$uuid" ]] && continue
	grep -q "nvidia.com/gpu=$(xargs <<<"$uuid")" <<<"$cdi" || missing=$((missing + 1))
done <<<"$gpus"
if [[ -n "$gpus" && $missing -eq 0 ]]; then ok "the CDI specification lists every GPU"; else bad "$missing GPU(s) missing from the CDI specification (nvidia-ctk cdi list)"; fi

# --- Checkpointing ----------------------------------------------------------
if criu check 2>&1 | grep -q 'Looks good'; then ok "criu check: Looks good ($(criu --version | head -1))"; else bad "criu check failed"; fi
check "cuda-checkpoint is installed" bash -c 'cuda-checkpoint --help 2>&1 | grep -q -- --action'

# --- Host inventory ---------------------------------------------------------
check "/etc/kybernate/host-inventory.yaml exists" test -s /etc/kybernate/host-inventory.yaml

# --- Kubernetes distribution: $DIST ------------------------------------------
config=$CONTAINERD_CONFIG
if [[ -f $config ]]; then
	# The main configuration and the files it imports.
	configs=("$config")
	[[ -n $CONTAINERD_DROPINS ]] && for f in "$CONTAINERD_DROPINS"/*.toml; do [[ -f $f ]] && configs+=("$f"); done
	check "containerd of $DIST knows the runtime nvidia" grep -q 'runtimes.*nvidia' "${configs[@]}"
	if grep -Eq 'default_runtime_name *= *"nvidia' "${configs[@]}"; then
		bad "the NVIDIA runtime is containerd's default runtime"
	else
		ok "the NVIDIA runtime is not containerd's default runtime"
	fi
	if grep -q 'runtimes.*kybernate' "${configs[@]}"; then
		ok "containerd of $DIST knows the runtime kybernate (Kybernate's shim)"
	else
		note "containerd of $DIST has no runtime kybernate yet; the disk tier needs it"
	fi
	check "containerd of $DIST runs containers with runc ($("$RUNC" --version 2>/dev/null | head -1))" "$RUNC" --version
	if [[ -n "$(ls "$KUBELET_DIR"/device-plugins/nvidia-gpu*.sock 2>/dev/null)" ]]; then
		bad "a socket of the NVIDIA device plugin exists"
	else
		ok "no NVIDIA device plugin runs on this node"
	fi
else
	bad "containerd configuration of $DIST not found at $config"
fi

echo "---"
echo "$pass passed, $fail failed, $warn warnings"
[[ $fail -eq 0 ]]
