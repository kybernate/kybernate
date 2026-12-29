#!/usr/bin/env bash
# Acceptance tests of phase 8, the Kubernetes side: the readiness of the
# nodes in the status of a Model, minReplicas, the start times per node and
# the actions through annotations. The dashboard has its own script.
#
#   hack/acceptance/phase8.sh <gpu-node-1> <gpu-node-2>
#
# Both nodes need at least GPUS GPUs and no pods holding them. The script
# reserves all their GPUs for the test and restores the previous
# reservations at the end, also when it fails. The server is the small
# OpenAI-compatible server of phase6.sh.
#
# Environment:
#   KUBECTL    kubectl command, for example "sudo k3s kubectl" (default kubectl)
#   NS         namespace for the models (default kybernate-acceptance-8)
#   IMAGE      PyTorch image with CUDA (default: the newest runtime image of pytorch/pytorch)
#   GPUS       GPUs per replica (default 1)
#   GATEWAY    namespace/service of the gateway (default kybernate-system/kybernate-gateway)
set -uo pipefail

N1=${1:?usage: $0 <gpu-node-1> <gpu-node-2>}
N2=${2:?usage: $0 <gpu-node-1> <gpu-node-2>}
KUBECTL=${KUBECTL:-kubectl}
NS=${NS:-kybernate-acceptance-8}
latest_pytorch_image() { # the tag latest of pytorch/pytorch is years old
	curl -fsSL 'https://hub.docker.com/v2/repositories/pytorch/pytorch/tags?page_size=100&ordering=last_updated&name=-runtime' |
		grep -oE '"name": *"[0-9]+\.[0-9]+\.[0-9]+-cuda[0-9.]+-cudnn[0-9]+-runtime"' | cut -d'"' -f4 | sort -V | tail -1
}
IMAGE=${IMAGE:-pytorch/pytorch:$(latest_pytorch_image)}
[[ "$IMAGE" == *: ]] && { echo "cannot find a PyTorch image, set IMAGE" >&2; exit 2; }
GPUS=${GPUS:-1}
GATEWAY=${GATEWAY:-kybernate-system/kybernate-gateway}
PORT=${PORT:-18088}
A=$NS-a B=$NS-b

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
	k uncordon "$N2" >/dev/null 2>&1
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

model() { # model <name> <images> <minReplicas> <minStandby>
	k -n "$NS" apply -f - >/dev/null <<EOF
apiVersion: kybernate.io/v1alpha1
kind: Model
metadata: { name: $1 }
spec:
  placement:
    nodeNames: [$N1, $N2]
    images: $2
  port: 8000
  minReplicas: $3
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

readiness() { jp -n "$NS" model "$1" -o jsonpath="{.status.nodes[?(@.name==\"$2\")].readiness.$3}"; }
has_readiness() { [[ -n $(readiness "$1" "$N1" source) && -n $(readiness "$1" "$N2" source) ]]; }
source_on() { [[ $(readiness "$1" "$2" source) == "$3" ]]; }
last_action() { jp -n "$NS" model "$1" -o jsonpath="{.status.lastAction.$2}"; }
action_done() { [[ $(last_action "$1" value) == "$2" && -z $(jp -n "$NS" model "$1" -o jsonpath="{.metadata.annotations.kybernate\.io/$3}") ]]; }
act() { k -n "$NS" annotate model "$1" --overwrite "kybernate.io/$2=$3" >/dev/null; }
running() { [[ $(replicas "$1") -ge "$2" ]]; }
none_running() { [[ $(replicas "$1") -eq 0 ]]; }
# fastest <model> is the node with the shortest readiness that can start a replica.
fastest() {
	local n best="" bs=
	for n in "$N1" "$N2"; do
		local src sec
		src=$(readiness "$1" "$n" source) sec=$(readiness "$1" "$n" seconds)
		case $src in Standby | Cache | Disk) ;; *) continue ;; esac
		if [[ -z $best ]] || awk "BEGIN { exit !($sec < $bs) }"; then best=$n bs=$sec; fi
	done
	echo "$best"
}
node_stats() { jp -n "$NS" model "$1" -o jsonpath='{range .status.stats.nodes[*]}{.name}{" "}{end}'; }

# --- T01 Readiness ------------------------------------------------------------
echo "--- T01 every node of a model reports how a replica would start there"
model "$A" Everywhere 0 0
expect "model a has an image on $N1" 900 ready_on "$A" "$N1"
expect "model a has an image on $N2" 900 ready_on "$A" "$N2"
expect "both nodes report their readiness" 180 has_readiness "$A"
# The planner writes the readiness in its next round, after the image is done.
from_image() { local src; src=$(readiness "$A" "$1" source); [[ ($src == Disk || $src == Cache) && -n $(readiness "$A" "$1" seconds) ]]; }
for n in "$N1" "$N2"; do
	expect "$n starts a from its image" 120 from_image "$n"
	echo "      $n: $(readiness "$A" "$n" source) in $(readiness "$A" "$n" seconds) s"
done

# --- T02 Standby --------------------------------------------------------------
echo "--- T02 with a standby, its node is the fastest"
k -n "$NS" patch model "$A" --type merge -p '{"spec":{"minStandby":1,"maxStandby":1}}' >/dev/null
standby_any() { standby_on "$A" "$N1" || standby_on "$A" "$N2"; }
expect "a standby of a waits" 600 standby_any
STANDBY_NODE=$N1
standby_on "$A" "$N2" && STANDBY_NODE=$N2
expect "$STANDBY_NODE reports Standby" 180 source_on "$A" "$STANDBY_NODE" Standby
check "$STANDBY_NODE is the fastest node" test "$(fastest "$A")" == "$STANDBY_NODE"

# --- T03 Wake -----------------------------------------------------------------
echo "--- T03 waking the model starts a replica on the fastest node"
FAST=$(fastest "$A")
act "$A" wake "t03"
expect "the gateway handled the action and removed the annotation" 60 action_done "$A" t03 wake
check "the action succeeded" test "$(last_action "$A" succeeded)" == true
expect "a replica runs" 300 running "$A" 1
check "it runs on $FAST, the fastest node" only_on "$A" "$FAST"
check "the replica answers" answers "$A"

# --- T04 End a replica --------------------------------------------------------
echo "--- T04 ending a replica lets its stream finish"
R1=$(k -n "$NS" get pods -l "kybernate.io/model=$A,kybernate.io/role=Replica" -o jsonpath='{.items[0].metadata.name}')
stream=$(mktemp)
curl -s -N -m 120 "$URL/v1/chat/completions" -H 'Content-Type: application/json' \
	-d "{\"model\":\"$A\",\"stream\":true,\"max_tokens\":12,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}" >"$stream" &
SP=$!
sleep 2
act "$A" end-replica "$R1"
expect "the gateway accepted ending $R1" 60 action_done "$A" "$R1" end-replica
wait $SP
check "the stream finished with all its tokens" bash -c "grep -q '\"11 \"' $stream && grep -q DONE $stream"
pod_gone() { ! k -n "$NS" get pod "$1" >/dev/null 2>&1; }
expect "the replica is gone" 120 pod_gone "$R1"
rm -f "$stream"

# --- T05 minReplicas ------------------------------------------------------------
echo "--- T05 minReplicas keeps a replica running"
k -n "$NS" patch model "$A" --type merge -p '{"spec":{"minReplicas":1}}' >/dev/null
expect "a replica starts without a request" 300 running "$A" 1
sleep 45 # longer than idleAfter
check "the replica is still running after idleAfter" running "$A" 1
# Only now: the stream of T04 may have started a second replica, which ends
# when it is idle.
R2=$(k -n "$NS" get pods -l "kybernate.io/model=$A,kybernate.io/role=Replica" -o jsonpath='{.items[0].metadata.name}')
act "$A" end-idle t05a
expect "end-idle was handled" 60 action_done "$A" t05a end-idle
check "end-idle kept the replica of minReplicas" bash -c "$KUBECTL -n $NS get pod $R2 >/dev/null 2>&1"
act "$A" end-replica "$R2"
expect "ending it was handled" 60 action_done "$A" "$R2" end-replica
check "ending the last replica below minReplicas was refused" test "$(last_action "$A" succeeded)" == false
k -n "$NS" patch model "$A" --type merge -p '{"spec":{"minReplicas":0}}' >/dev/null
act "$A" end-idle t05b
expect "end-idle was handled again" 60 action_done "$A" t05b end-idle
expect "without minReplicas, end-idle ended the replica" 120 none_running "$A"

# --- T06 Build on a node ----------------------------------------------------------
echo "--- T06 building on a node on demand"
model "$B" OnDemand 0 0
expect "model b is ready" 900 model_ready "$B"
first=$N1 second=$N2
if ready_on "$B" "$N2"; then first=$N2 second=$N1; fi
check "only $first has an image of b" test "$(node_phase "$B" "$second")" == Pending
expect "$second reports Build" 180 source_on "$B" "$second" Build
act "$B" build-on "$second"
expect "build-on was handled" 60 action_done "$B" "$second" build-on
expect "$second builds and gets an image of b" 900 ready_on "$B" "$second"
expect "$second reports a start from its image" 180 bash -c "$(declare -f k jp readiness); KUBECTL='$KUBECTL' NS='$NS'; s=\$(readiness $B $second source); [[ \$s == Disk || \$s == Cache || \$s == Standby ]]"

# --- T07 Start times per node ----------------------------------------------------
echo "--- T07 start times per node"
start_node() { jp -n "$NS" model "$1" -o jsonpath='{.status.lastActivation.node}'; }
start_value_is() { [[ $(start_node "$1") != "" && $(jp -n "$NS" model "$1" -o jsonpath='{.status.lastActivation.time}') != "$2" ]]; }
# start_times_on <model> <node>: the node has a measured start time of its own.
start_times_on() {
	[[ -n $(jp -n "$NS" model "$1" -o jsonpath="{.status.stats.nodes[?(@.name==\"$2\")].standbySeconds}{.status.stats.nodes[?(@.name==\"$2\")].cachedImageSeconds}{.status.stats.nodes[?(@.name==\"$2\")].imageSeconds}") ]]
}
wake_on() { # wake_on <model> <value>: wake it and wait until a replica runs and the start is recorded
	local before
	before=$(jp -n "$NS" model "$1" -o jsonpath='{.status.lastActivation.time}')
	act "$1" wake "$2"
	expect "woke $1 ($2)" 60 action_done "$1" "$2" wake
	expect "a replica of $1 runs" 300 running "$1" 1
	expect "the start of $1 is recorded with its node" 60 start_value_is "$1" "$before"
}
end_all() { act "$1" end-idle "$2"; expect "the replicas of $1 ended" 120 none_running "$1"; }
end_all "$B" t07a
wake_on "$B" t07b
FIRST=$(start_node "$B")
end_all "$B" t07c
k cordon "$FIRST" >/dev/null
wake_on "$B" t07d
SECOND=$(start_node "$B")
k uncordon "$FIRST" >/dev/null
check "the second start ran on the other node ($FIRST, then $SECOND)" test "$FIRST" != "$SECOND"
expect "status.stats.nodes has a start time for $FIRST" 180 start_times_on "$B" "$FIRST"
expect "status.stats.nodes has a start time for $SECOND" 180 start_times_on "$B" "$SECOND"

echo
echo "$pass passed, $fail failed"
(( fail == 0 ))
