#!/usr/bin/env bash
# Acceptance tests of phase 7 (models on several nodes) on a real GPU cluster
# with Kybernate installed, its leases, the disk tier and the gateway enabled.
#
#   hack/acceptance/phase7.sh <gpu-node-1> <gpu-node-2>
#
# Both nodes need at least GPUS GPUs and no pods holding them. The script
# reserves all their GPUs for the test and restores the previous
# reservations at the end, also when it fails; it also uncordons the first
# node, which T05 cordons. Every node builds its own image of a model, so the
# nodes need not have the same GPUs, CPUs or drivers. The server is the
# small OpenAI-compatible server of phase6.sh.
#
# Environment:
#   KUBECTL    kubectl command, for example "sudo k3s kubectl" or "k0s kubectl" (default kubectl)
#   NS         namespace for the models (default kybernate-acceptance-7)
#   IMAGE      PyTorch image with CUDA (default: the newest runtime image of pytorch/pytorch)
#   GPUS       GPUs per replica (default 1)
#   GATEWAY    namespace/service of the gateway (default kybernate-system/kybernate-gateway)
set -uo pipefail

N1=${1:?usage: $0 <gpu-node-1> <gpu-node-2>}
N2=${2:?usage: $0 <gpu-node-1> <gpu-node-2>}
KUBECTL=${KUBECTL:-kubectl}
NS=${NS:-kybernate-acceptance-7}
latest_pytorch_image() { # the tag latest of pytorch/pytorch is years old
	curl -fsSL 'https://hub.docker.com/v2/repositories/pytorch/pytorch/tags?page_size=100&ordering=last_updated&name=-runtime' |
		grep -oE '"name": *"[0-9]+\.[0-9]+\.[0-9]+-cuda[0-9.]+-cudnn[0-9]+-runtime"' | cut -d'"' -f4 | sort -V | tail -1
}
IMAGE=${IMAGE:-pytorch/pytorch:$(latest_pytorch_image)}
[[ "$IMAGE" == *: ]] && { echo "cannot find a PyTorch image, set IMAGE" >&2; exit 2; }
GPUS=${GPUS:-1}
GATEWAY=${GATEWAY:-kybernate-system/kybernate-gateway}
PORT=${PORT:-18087}
A=$NS-a C=$NS-c D=$NS-d

k() { $KUBECTL "$@"; }
pass=0 fail=0
ok()  { printf 'PASS  %s\n' "$1"; pass=$((pass + 1)); }
bad() { printf 'FAIL  %s\n' "$1"; fail=$((fail + 1)); }
expect() { # expect <description> <timeout seconds> <command...>
	local desc=$1 timeout=$2; shift 2
	local start=$SECONDS
	until "$@" >/dev/null 2>&1; do
		if (( SECONDS - start >= timeout )); then bad "$desc (not within ${timeout}s)"; return 1; fi
		sleep 2
	done
	ok "$desc ($((SECONDS - start))s)"
}
check() { local desc=$1; shift; if "$@" >/dev/null 2>&1; then ok "$desc"; else bad "$desc"; fi; }
jp() { k get "$@" 2>/dev/null; }

node_phase() { jp -n "$NS" model "$1" -o jsonpath="{.status.nodes[?(@.name==\"$2\")].phase}"; }
node_image() { jp -n "$NS" model "$1" -o jsonpath="{.status.nodes[?(@.name==\"$2\")].image}"; }
ready_on()   { [[ $(node_phase "$1" "$2") == Ready ]]; }
# replica_nodes <model> lists the nodes of its running replicas, one per line.
replica_nodes() {
	k -n "$NS" get pods -l "kybernate.io/model=$1,kybernate.io/role=Replica" --field-selector=status.phase=Running \
		-o jsonpath='{range .items[*]}{.spec.nodeName}{"\n"}{end}' 2>/dev/null | sort
}
replicas() { replica_nodes "$1" | grep -c .; }
spread()   { [[ $(replica_nodes "$1" | sort -u | grep -c .) -ge 2 ]]; }
only_on()  { [[ $(replica_nodes "$1" | sort -u | tr -d '\n') == "$2" ]]; }
standby_on() { # standby_on <model> <node>: a suspended standby waits there
	local p
	for p in $(k -n "$NS" get pods -l "kybernate.io/model=$1,kybernate.io/role=Standby" --field-selector "spec.nodeName=$2" -o jsonpath='{.items[*].metadata.name}'); do
		[[ $(jp -n "$NS" gpuworkload "$p" -o jsonpath='{.status.phase}') == Suspended ]] && return 0
	done
	return 1
}
images_on() { jp gpunode "$1" -o jsonpath="{range .status.images[?(@.namespace==\"$NS\")]}{.pod} {end}"; }
holds()     { [[ $(images_on "$1") == *"$2"* ]]; }
no_images() { [[ -z $(images_on "$N1") && -z $(images_on "$N2") ]]; }
no_builds() { [[ -z $(k -n "$NS" get pods -l kybernate.io/role=Build -o name 2>/dev/null) ]]; }
# leases_on_both <model>: the GPUWorkloads of its running replicas hold GPUs
# on two nodes.
leases_on_both() {
	local p out=""
	for p in $(running_replicas "$1"); do
		out+="$(jp -n "$NS" gpuworkload "$p" -o jsonpath='{.status.nodeName} {.status.containers[*].leasedGPUs}')"$'\n'
	done
	LEASES=$out
	[[ $(grep 'GPU-' <<<"$out" | cut -d' ' -f1 | sort -u | grep -c .) -ge 2 ]]
}
# running_replicas <model> lists its running replicas that are not being deleted.
running_replicas() {
	k -n "$NS" get pods -l "kybernate.io/model=$1,kybernate.io/role=Replica" --field-selector=status.phase=Running \
		-o jsonpath='{range .items[*]}{.metadata.name} {.metadata.deletionTimestamp}{"\n"}{end}' 2>/dev/null | awk 'NF == 1 { print $1 }'
}
two_new_replicas() { [[ $(running_replicas "$1" | grep -vxF "$2" | grep -c .) -ge 2 ]]; }
no_replicas() { [[ -z $(k -n "$NS" get pods -l "kybernate.io/model=$1,kybernate.io/role=Replica" -o name 2>/dev/null) ]]; }
model_ready() { [[ $(jp -n "$NS" model "$1" -o jsonpath='{.status.phase}') == Ready ]]; }
start_source() { jp -n "$NS" model "$1" -o jsonpath='{.status.lastActivation.source}'; }
start_node() { jp -n "$NS" model "$1" -o jsonpath='{.status.lastActivation.node}'; }

# --- Preparation ---------------------------------------------------------
declare -A PREVIOUS
for n in "$N1" "$N2"; do
	count=$(jp gpunode "$n" -o jsonpath='{.status.gpuCount}')
	if [[ -z $count || $count -lt $GPUS ]]; then echo "node $n has no GPUNode with $GPUS GPUs" >&2; exit 2; fi
	PREVIOUS[$n]=$(jp gpunode "$n" -o jsonpath='{.spec.reservedGPUs}')
done
stop_load() { local p; for p in $(jobs -p); do [[ $p == "${PF:-}" ]] || kill "$p" 2>/dev/null; done; }
cleanup() {
	stop_load
	if [[ -n ${PF:-} ]]; then kill "$PF" 2>/dev/null; pkill -f "port-forward svc/${GATEWAY##*/} $PORT:80" 2>/dev/null; fi
	k uncordon "$N1" >/dev/null 2>&1
	k delete namespace "$NS" --wait=true >/dev/null 2>&1
	for n in "$N1" "$N2"; do
		k patch gpunode "$n" --type merge -p "{\"spec\":{\"reservedGPUs\":${PREVIOUS[$n]:-[]}}}" >/dev/null 2>&1
	done
}
trap cleanup EXIT
trap 'exit 130' INT TERM
for n in "$N1" "$N2"; do
	all=$(jp gpunode "$n" -o jsonpath='{range .status.gpus[*]}"{.uuid}",{end}')
	k patch gpunode "$n" --type merge -p "{\"spec\":{\"reservedGPUs\":[${all%,}]}}" >/dev/null
done
k create namespace "$NS" >/dev/null 2>&1
# Clusters with a hardened Pod Security default, such as RKE2 with the CIS
# profile, admit the test pods only with this label.
k label namespace "$NS" pod-security.kubernetes.io/enforce=privileged --overwrite >/dev/null

k -n "$NS" apply -f - >/dev/null <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata: { name: server }
data:
  server.py: |
    # A small OpenAI-compatible server. It keeps 1 GiB per GPU in GPU memory
    # and checks on every completion that the memory still holds its value.
    import json, os, sys, time, torch
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    name = os.environ["MODEL"]
    n = torch.cuda.device_count()
    mem = [torch.full((256 * 1024 * 1024,), 7.0, device=f"cuda:{i}") for i in range(n)]
    def healthy():
        for t in mem:
            if float(t.sum()) != 7.0 * t.numel():
                return False
        torch.cuda.synchronize()
        return True
    class H(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"
        def log_message(self, *a): pass
        def reply(self, code, obj):
            b = json.dumps(obj).encode()
            self.send_response(code); self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(b))); self.end_headers(); self.wfile.write(b)
        def do_GET(self):
            # The health check must answer without the GPU: while the
            # workload is suspended, CUDA calls wait, and a waiting probe
            # connection would end up in the image.
            if self.path == "/health": return self.reply(200, {})
            if self.path == "/v1/models": return self.reply(200, {"data": [{"id": name}]})
            self.reply(404, {})
        def do_POST(self):
            req = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
            if req.get("model") != name: return self.reply(404, {"error": {"message": "unknown model"}})
            ok = healthy()
            text = f"{name} pid {os.getpid()} gpus {n} memory {'ok' if ok else 'CORRUPT'}"
            if not req.get("stream"):
                return self.reply(200, {"model": name, "choices": [{"message": {"role": "assistant", "content": text}}]})
            self.send_response(200); self.send_header("Content-Type", "text/event-stream")
            self.send_header("Transfer-Encoding", "chunked"); self.end_headers()
            def chunk(s):
                b = s.encode(); self.wfile.write(b"%x\r\n%s\r\n" % (len(b), b)); self.wfile.flush()
            for i in range(int(req.get("max_tokens", 8))):
                chunk("data: " + json.dumps({"choices": [{"delta": {"content": f"{i} "}}]}) + "\n\n")
                time.sleep(0.5)
            chunk("data: [DONE]\n\n"); self.wfile.write(b"0\r\n\r\n"); self.wfile.flush()
    print("serving", name, "on", n, "GPUs", flush=True)
    ThreadingHTTPServer(("0.0.0.0", 8000), H).serve_forever()
EOF

model() { # model <name> <images> <maxReplicasPerNode> <minStandby>
	k -n "$NS" apply -f - >/dev/null <<EOF
apiVersion: kybernate.io/v1alpha1
kind: Model
metadata: { name: $1 }
spec:
  placement:
    nodeNames: [$N1, $N2]
    images: $2
    maxReplicasPerNode: $3
  port: 8000
  idleAfter: 30s
  maxReplicas: 2
  requestsPerReplica: 1
  minStandby: $4
  maxStandby: $4
  build: { inputTokens: [16], requests: 2, concurrency: 2, outputTokens: 2 }
  template:
    spec:
      runtimeClassName: kybernate
      containers:
        - name: server
          image: $IMAGE
          command: ["python", "-u", "/srv/server.py"]
          env: [{ name: MODEL, value: "$1" }]
          readinessProbe: { httpGet: { path: /health, port: 8000 }, periodSeconds: 1 }
          resources: { limits: { kybernate.io/gpu: $GPUS } }
          volumeMounts: [{ name: srv, mountPath: /srv }]
      volumes: [{ name: srv, configMap: { name: server } }]
EOF
}

# The forward ends when the gateway's pod is replaced; start it again then.
( while true; do k -n "${GATEWAY%%/*}" port-forward "svc/${GATEWAY##*/}" "$PORT:80" >/dev/null 2>&1; sleep 1; done ) &
PF=$!
URL=http://127.0.0.1:$PORT
expect "the gateway answers" 60 curl -sf -m 5 "$URL/healthz"
ask() { curl -s -m 900 "$URL/v1/chat/completions" -H 'Content-Type: application/json' -d "{\"model\":\"$1\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"; }
answers() { ask "$1" | grep -q "\"$1 pid .* memory ok\""; }
# load <model> <streams> <tokens> keeps streams of the model busy in the
# background, two tokens per second.
load() {
	local i
	for ((i = 0; i < $2; i++)); do
		curl -s -N -m 900 "$URL/v1/chat/completions" -H 'Content-Type: application/json' \
			-d "{\"model\":\"$1\",\"stream\":true,\"max_tokens\":$3,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}" >/dev/null &
		sleep 1
	done
}
all_answer() { local i; for i in 1 2 3 4; do answers "$1" || return 1; done; }

# --- T01 An image per node -------------------------------------------------
echo "--- T01 with images: Everywhere, both nodes build their own image"
model "$A" Everywhere 0 0
expect "model a has an image on $N1" 900 ready_on "$A" "$N1"
expect "model a has an image on $N2" 900 ready_on "$A" "$N2"
IMG1=$(node_image "$A" "$N1") IMG2=$(node_image "$A" "$N2")
check "the images of the two nodes have different names" test "$IMG1" != "$IMG2"
both_hold() { holds "$N1" "$IMG1" && holds "$N2" "$IMG2"; }
expect "each node reports its own image" 120 both_hold
expect "the build pods are gone" 120 no_builds

# --- T02 Spread under load ---------------------------------------------------
echo "--- T02 under load, the replicas of a spread over both nodes"
check "model a answers through the gateway" answers "$A"
load "$A" 2 240
expect "model a runs a replica on each node" 600 spread "$A"
check "the replicas answer, their GPU memory intact" all_answer "$A"
# The node agent records a lease in the GPUWorkload a moment after the start.
expect "the GPUWorkloads of the replicas hold GPUs on both nodes" 60 leases_on_both "$A" || echo "      leases: $(tr '\n' ';' <<<"$LEASES")"

# --- T03 Losing a replica ----------------------------------------------------
echo "--- T03 one replica goes, the other answers, and a new one starts"
gone=$(k -n "$NS" get pods -l "kybernate.io/model=$A,kybernate.io/role=Replica" --field-selector "spec.nodeName=$N1" -o jsonpath='{.items[0].metadata.name}')
stop_load
k -n "$NS" delete pod "$gone" --wait=false >/dev/null
check "model a answers without its replica on $N1" answers "$A"
load "$A" 3 240
expect "model a runs two replicas again, a new one for the deleted" 600 two_new_replicas "$A" "$gone"
check "the images are unchanged" test "$(node_image "$A" "$N1") $(node_image "$A" "$N2")" == "$IMG1 $IMG2"
stop_load
k -n "$NS" delete model "$A" --wait=true >/dev/null

# --- T04 Builds on demand ----------------------------------------------------
echo "--- T04 with images: OnDemand, the second node builds only when needed"
model "$C" OnDemand 1 0
expect "model c is ready" 900 model_ready "$C"
first=$N1 second=$N2
if ready_on "$C" "$N2"; then first=$N2 second=$N1; fi
check "only $first has an image of c, $second waits" test "$(node_phase "$C" "$second")" == Pending
check "model c answers" answers "$C"
check "its replica runs on $first" only_on "$C" "$first"
load "$C" 2 300
expect "with one replica per node, $second builds an image of c" 900 ready_on "$C" "$second"
expect "model c runs a replica on each node" 600 spread "$C"
stop_load

# --- T05 Cordon --------------------------------------------------------------
echo "--- T05 a cordoned node takes no new replicas"
expect "the replicas of c end after idleAfter" 300 no_replicas "$C"
k cordon "$N1" >/dev/null
n1_unavailable() { [[ $(node_phase "$C" "$N1") == Unavailable ]]; }
expect "c reports $N1 as unavailable" 60 n1_unavailable
check "model c answers" answers "$C"
check "its replica runs on $N2" only_on "$C" "$N2"
k uncordon "$N1" >/dev/null
expect "after uncordon, $N1 is ready again for c" 60 ready_on "$C" "$N1"
k -n "$NS" delete model "$C" --wait=true >/dev/null

# --- T06 Standbys on both nodes ----------------------------------------------
echo "--- T06 the standbys of a model spread over its nodes"
model "$D" Everywhere 0 2
expect "model d has an image on $N1" 900 ready_on "$D" "$N1"
expect "model d has an image on $N2" 900 ready_on "$D" "$N2"
expect "a standby of d waits on $N1" 600 standby_on "$D" "$N1"
expect "a standby of d waits on $N2" 600 standby_on "$D" "$N2"
check "model d answers" answers "$D"
from_standby() { [[ $(start_source "$D") == Standby ]]; }
expect "d started from a standby" 30 from_standby
check "the start names its node" test -n "$(start_node "$D")"

# --- T07 Cleanup -------------------------------------------------------------
echo "--- T07 the images of a deleted model go on both nodes"
k -n "$NS" delete model "$D" --wait=true >/dev/null
expect "no image of this run is left on $N1 and $N2" 600 no_images

echo
echo "$pass passed, $fail failed"
(( fail == 0 ))
