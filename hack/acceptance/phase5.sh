#!/usr/bin/env bash
# Acceptance tests of phase 5 (the disk tier) on a real GPU cluster with
# Kybernate installed, its leases and the disk tier enabled.
#
#   hack/acceptance/phase5.sh <gpu-node>
#
# The node needs at least two GPUs and no pods holding them. The script
# reserves all GPUs of the node for the test and restores the previous
# reservations at the end, also when it fails. It runs PyTorch pods in the
# namespace kybernate-acceptance.
#
# Environment:
#   KUBECTL    kubectl command, for example "sudo k3s kubectl" or "k0s kubectl" (default kubectl)
#   NS         namespace for the test pods (default kybernate-acceptance)
#   IMAGE      PyTorch image with CUDA (default: the newest runtime image of pytorch/pytorch)
set -uo pipefail

NODE=${1:?usage: $0 <gpu-node>}
KUBECTL=${KUBECTL:-kubectl}
NS=${NS:-kybernate-acceptance}
latest_pytorch_image() { # the tag latest of pytorch/pytorch is years old
	curl -fsSL 'https://hub.docker.com/v2/repositories/pytorch/pytorch/tags?page_size=100&ordering=last_updated&name=-runtime' |
		grep -oE '"name": *"[0-9]+\.[0-9]+\.[0-9]+-cuda[0-9.]+-cudnn[0-9]+-runtime"' | cut -d'"' -f4 | sort -V | tail -1
}
IMAGE=${IMAGE:-pytorch/pytorch:$(latest_pytorch_image)}
[[ "$IMAGE" == *: ]] && { echo "cannot find a PyTorch image, set IMAGE" >&2; exit 2; }
RC=kybernate
RES=kybernate.io/gpu

k() { $KUBECTL "$@"; }
pass=0 fail=0
ok()  { printf 'PASS  %s\n' "$1"; pass=$((pass + 1)); }
bad() { printf 'FAIL  %s\n' "$1"; fail=$((fail + 1)); }
expect() { # expect <description> <timeout seconds> <command...>
	local desc=$1 timeout=$2; shift 2
	local start=$SECONDS
	until "$@" >/dev/null 2>&1; do
		if (( SECONDS - start >= timeout )); then bad "$desc (not within ${timeout}s)"; return 1; fi
		sleep 1
	done
	ok "$desc ($((SECONDS - start))s)"
}
check() { local desc=$1; shift; if "$@" >/dev/null 2>&1; then ok "$desc"; else bad "$desc"; fi; }

jp()        { k get "$@" 2>/dev/null; }
field()     { jp -n "$NS" gpuworkload "$1" -o jsonpath="{.status.$2}"; }
is_phase()  { [[ "$(field "$1" phase)" == "$2" ]]; }
leased()    { field "$1" 'containers[0].leasedGPUs' | tr -d '[]"'; }
pod_ready() { [[ "$(jp -n "$NS" pod "$1" -o jsonpath='{.status.containerStatuses[0].ready}')" == true ]]; }
pod_cond()  { jp -n "$NS" pod "$1" -o jsonpath="{.status.conditions[?(@.type==\"$2\")].status}"; }
restarts()  { jp -n "$NS" pod "$1" -o jsonpath='{.status.containerStatuses[0].restartCount}'; }
state()     { k -n "$NS" patch gpuworkload "$1" --type merge -p "{\"spec\":{\"state\":\"$2\"}}" >/dev/null; }
image_of()  { jp gpunode "$NODE" -o jsonpath="{.status.images[?(@.pod==\"$1\")].sizeBytes}"; }
has_image() { [[ -n $(image_of "$1") ]]; }
no_image()  { [[ -z $(image_of "$1") ]]; }
last_step() { k -n "$NS" logs "$1" -c main --tail=1 2>/dev/null | grep -o 'step [0-9]*' | awk '{print $2}'; }
continues() { # continues <pod> <step>: the counter is past step and still correct
	local s; s=$(last_step "$1")
	[[ -n "$s" ]] && (( s > $2 )) && k -n "$NS" logs "$1" -c main --tail=1 | grep -q ok=True
}

# workload <name> <gpus> [annotation=value ...]: a PyTorch counter that keeps
# 1 GiB per GPU and checks after every step that GPU memory still holds the
# expected value. With two GPUs, one process per GPU.
workload() {
	local name=$1 gpus=$2 cmd ann="kybernate.io/isolation: strict"; shift 2
	for a in "$@"; do ann+=", ${a%%=*}: \"${a#*=}\""; done
	if [[ "$gpus" == 2 ]]; then
		cmd='python /w/run.py 0 & python /w/run.py 1 & wait'
	else
		cmd='python /w/run.py 0'
	fi
	k -n "$NS" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $name
  annotations: { $ann }
spec:
  runtimeClassName: $RC
  restartPolicy: Never
  nodeSelector:
    kubernetes.io/hostname: $NODE
  readinessGates:
    - conditionType: kybernate.io/gpu-ready
  containers:
    - name: main
      image: $IMAGE
      command: ["sh", "-c", "$cmd"]
      resources:
        limits:
          $RES: $gpus
      volumeMounts: [{name: w, mountPath: /w}]
  volumes: [{name: w, configMap: {name: counter}}]
EOF
}

original=$(jp gpunode "$NODE" -o jsonpath='{.spec.reservedGPUs}')
cleanup() {
	echo "--- cleanup"
	k delete namespace "$NS" --wait=true --timeout=180s >/dev/null 2>&1
	k patch gpunode "$NODE" --type merge -p "{\"spec\":{\"reservedGPUs\":${original:-null}}}" >/dev/null
}
trap cleanup EXIT

echo "--- preconditions on $NODE"
mapfile -t gpus < <(jp gpunode "$NODE" -o jsonpath='{range .status.gpus[*]}{.uuid}{"\n"}{end}')
n=${#gpus[@]}
(( n >= 2 )) || { echo "the node needs at least two GPUs, found $n" >&2; exit 2; }
held=$(jp gpunode "$NODE" -o jsonpath='{.status.gpus[*].allocatedTo[*].name}{.status.gpus[*].leasedTo.name}')
[[ -z "$held" ]] || { echo "pods hold GPUs of the node: $held" >&2; exit 2; }
list=$(printf '"%s",' "${gpus[@]}"); list="[${list%,}]"
k patch gpunode "$NODE" --type merge -p "{\"spec\":{\"reservedGPUs\":$list}}" >/dev/null
until [[ "$(k get namespace "$NS" -o jsonpath='{.status.phase}' 2>/dev/null)" != Terminating ]]; do sleep 2; done
k create namespace "$NS" >/dev/null 2>&1 || true
# Clusters with a hardened Pod Security default, such as RKE2 with the CIS
# profile, admit the test pods only with this label.
k label namespace "$NS" pod-security.kubernetes.io/enforce=privileged --overwrite >/dev/null
k -n "$NS" apply -f - >/dev/null <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata: {name: counter}
data:
  run.py: |
    import datetime, sys, time, torch
    dev = int(sys.argv[1]) if len(sys.argv) > 1 else 0
    def log(m): print(f"[{datetime.datetime.now().strftime('%H:%M:%S')}] gpu{dev} {m}", flush=True)
    log(f"started, {torch.cuda.device_count()} GPU(s) visible")
    a = torch.zeros(256 * 1024 * 1024, device=f"cuda:{dev}")
    i = 0
    while True:
        a.add_(1); i += 1
        torch.cuda.synchronize(dev); v = float(a[0])
        log(f"step {i} ok={v == i}")
        time.sleep(1)
EOF
expect "all $n GPUs of the node are in the pool" 30 bash -c "[[ \$($KUBECTL get gpunode $NODE -o jsonpath='{.status.reservedCount}') == $n ]]"

echo "--- T01 the RuntimeClass uses Kybernate's shim, the node reports its tiers"
check "the handler of the RuntimeClass $RC is kybernate" test "$(jp runtimeclass "$RC" -o jsonpath='{.handler}')" == kybernate
expect "the GPUNode reports the disk use" 90 bash -c "[[ -n \"\$($KUBECTL get gpunode $NODE -o jsonpath='{.status.tiers.diskUsedBytes}')\" ]]"

echo "--- T02 to disk and back"
workload a 1
expect "pod a runs and is ready" 600 pod_ready a
expect "the condition kybernate.io/gpu-ready is True" 30 bash -c "[[ \$($KUBECTL -n $NS get pod a -o jsonpath='{.status.conditions[?(@.type==\"kybernate.io/gpu-ready\")].status}') == True ]]"
expect "its counter runs" 30 continues a 2
state a Disk
expect "a is on disk" 300 is_phase a Disk
check "the park took $(field a lastParkSeconds) s" test -n "$(field a lastParkSeconds)"
check "a holds no GPU" test -z "$(leased a)"
expect "the GPUNode lists the image of a" 90 has_image a
check "the pod is not ready while on disk" test "$(pod_cond a kybernate.io/gpu-ready)" == False
check "the pod is still Running, without restarts" test "$(jp -n "$NS" pod a -o jsonpath='{.status.phase}')/$(restarts a)" == Running/0
s1=$(last_step a)
state a Running
expect "a runs again" 300 is_phase a Running
check "the restore took $(field a lastRestoreSeconds) s, the resume $(field a lastResumeSeconds) s" test -n "$(field a lastRestoreSeconds)"
expect "its counter continues correctly" 60 continues a "$s1"
expect "the pod is ready again" 30 pod_ready a
check "no restart" test "$(restarts a)" == 0

echo "--- T03 from disk to suspended and on"
state a Disk
expect "a is on disk" 300 is_phase a Disk
state a Suspended
expect "a is read back and Suspended" 300 is_phase a Suspended
s1=$(last_step a)
state a Running
expect "a resumes" 120 is_phase a Running
expect "its counter continues correctly" 60 continues a "$s1"

echo "--- T04 two GPUs, two processes, launched as a cuda-checkpoint job"
# a goes to disk, so that two GPUs are free also on a node with only two.
state a Disk
expect "a is on disk and frees its GPU" 300 is_phase a Disk
workload t 2
expect "pod t runs" 600 pod_ready t
expect "both processes run" 60 bash -c "$KUBECTL -n $NS logs t -c main | grep -q 'gpu1 step' && $KUBECTL -n $NS logs t -c main | grep -q 'gpu0 step'"
cid=$(jp -n "$NS" pod t -o jsonpath='{.status.containerStatuses[0].containerID}')
state t Disk
expect "t is on disk" 300 is_phase t Disk
state t Running
expect "t runs again" 300 is_phase t Running
expect "both counters continue correctly" 60 bash -c "for d in 0 1; do $KUBECTL -n $NS logs t -c main --tail=4 | grep \"gpu\$d step\" | tail -1 | grep -q ok=True || exit 1; done"
check "the container was not replaced" test "$(jp -n "$NS" pod t -o jsonpath='{.status.containerStatuses[0].containerID}')" == "$cid"
k -n "$NS" delete pod t --wait=true >/dev/null

echo "--- T05 an image starts a standby that resumes on any GPU"
workload src 1 kybernate.io/keep-image=true
expect "pod src runs" 600 pod_ready src
expect "its counter runs" 30 continues src 3
state src Disk
expect "src is on disk" 300 is_phase src Disk
s1=$(last_step src)
workload sb 1 kybernate.io/restore-from=src kybernate.io/standby=true
expect "the standby sb is Suspended" 300 is_phase sb Suspended
check "sb holds no GPU" test -z "$(leased sb)"
check "sb is not ready" test "$(pod_cond sb kybernate.io/gpu-ready)" != True
workload busy 1
expect "another pod runs" 600 pod_ready busy
state sb Running
expect "sb resumes" 120 is_phase sb Running
gb=$(leased sb)
check "sb holds one GPU ($gb), not the one of busy" test -n "$gb" -a "$gb" != "$(leased busy)"
expect "sb continues the counter of src correctly" 60 continues sb "$s1"
expect "sb is ready" 30 pod_ready sb

echo "--- T06 images and their pods"
k -n "$NS" delete pod src --wait=true >/dev/null
expect "the kept image of src stays after its pod is gone" 90 has_image src
state a Disk
expect "a is on disk" 300 is_phase a Disk
k -n "$NS" delete pod a --wait=true >/dev/null
expect "the image of a goes with its pod" 90 no_image a

echo "---"
echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
