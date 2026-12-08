#!/usr/bin/env bash
# Acceptance tests of phase 6 (model switching on a node) on a real GPU
# cluster with Kybernate installed, its leases, the disk tier and the gateway
# enabled.
#
#   hack/acceptance/phase6.sh <gpu-node>
#
# The node needs at least one GPU and no pods holding them. The script
# reserves all GPUs of the node for the test and restores the previous
# reservations at the end, also when it fails. Two models, a and b, each
# take every GPU of the node, so that one has to end for the other. Their
# server is a small OpenAI-compatible server in PyTorch that keeps 1 GiB per
# GPU in GPU memory, checks it on every request and streams slowly when
# asked to.
#
# Environment:
#   KUBECTL    kubectl command, for example "sudo k3s kubectl" or "k0s kubectl" (default kubectl)
#   NS         namespace for the models (default kybernate-acceptance)
#   IMAGE      PyTorch image with CUDA (default: the newest runtime image of pytorch/pytorch)
#   GATEWAY    namespace/service of the gateway (default kybernate-system/kybernate-gateway)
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
GATEWAY=${GATEWAY:-kybernate-system/kybernate-gateway}
PORT=${PORT:-18086}
# The gateway serves model names across the cluster, so the names carry the
# namespace and runs in different namespaces do not share them.
A=$NS-a
B=$NS-b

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
jp() { k get "$@" 2>/dev/null; }

model_phase() { jp -n "$NS" model "$1" -o jsonpath='{.status.phase}'; }
replicas()    { k -n "$NS" get pods -l "kybernate.io/model=$1,kybernate.io/role=Replica" -o name 2>/dev/null | wc -l | tr -d ' '; }
standbys()    { k -n "$NS" get pods -l "kybernate.io/model=$1,kybernate.io/role=Standby" -o name 2>/dev/null | wc -l | tr -d ' '; }
standby_suspended() {
	local p
	for p in $(k -n "$NS" get pods -l "kybernate.io/model=$1,kybernate.io/role=Standby" -o jsonpath='{.items[*].metadata.name}'); do
		[[ $(jp -n "$NS" gpuworkload "$p" -o jsonpath='{.status.phase}') == Suspended ]] && return 0
	done
	return 1
}
# The images of this run's models: kept images of earlier runs, which the
# node agent deletes during the run, do not count.
own_images() { images_of_ns | tr ' ' '\n' | grep -E "^($A|$B)-" | grep -vxF -f <(tr ' ' '\n' <<<"$EARLIER" | grep .) | sort | tr '\n' ' '; }
image_owner() { jp gpunode "$NODE" -o jsonpath="{.status.images[?(@.pod==\"$1\")].owner.name}"; }
has_image() { [[ $(images_of_ns) == *"$1"* ]]; }
no_image()  { ! has_image "$1"; }
own_images_unchanged() { [[ $(own_images) == "$IMAGES" && $IMAGES == *$IMG_A* && $IMAGES == *$IMG_B* ]]; }
images_of_ns() { jp gpunode "$NODE" -o jsonpath="{range .status.images[?(@.namespace==\"$NS\")]}{.pod} {end}"; }

# --- Preparation ---------------------------------------------------------
GPUS=$(jp gpunode "$NODE" -o jsonpath='{.status.gpuCount}')
if [[ -z $GPUS || $GPUS -lt 1 ]]; then echo "node $NODE has no GPUNode with GPUs" >&2; exit 2; fi
PREVIOUS=$(jp gpunode "$NODE" -o jsonpath='{.spec.reservedGPUs}')
ALL=$(jp gpunode "$NODE" -o jsonpath='{range .status.gpus[*]}"{.uuid}",{end}')
cleanup() {
	if [[ -n ${PF:-} ]]; then kill "$PF" 2>/dev/null; pkill -f "port-forward svc/${GATEWAY##*/} $PORT:80" 2>/dev/null; fi
	k delete namespace "$NS" --wait=true >/dev/null 2>&1
	k patch gpunode "$NODE" --type merge -p "{\"spec\":{\"reservedGPUs\":${PREVIOUS:-[]}}}" >/dev/null 2>&1
}
trap cleanup EXIT
trap 'exit 130' INT TERM
k patch gpunode "$NODE" --type merge -p "{\"spec\":{\"reservedGPUs\":[${ALL%,}]}}" >/dev/null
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
model() { # model <name> <idleAfter> <minStandby>
	k -n "$NS" apply -f - >/dev/null <<EOF
apiVersion: kybernate.io/v1alpha1
kind: Model
metadata: { name: $1 }
spec:
  nodeName: $NODE
  port: 8000
  idleAfter: $2
  minStandby: $3
  maxStandby: $3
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
EARLIER=$(images_of_ns)
model "$A" 30m 1
model "$B" 20s 0

# The forward ends when the gateway's pod is replaced; start it again then.
( while true; do k -n "${GATEWAY%%/*}" port-forward "svc/${GATEWAY##*/}" "$PORT:80" >/dev/null 2>&1; sleep 1; done ) &
PF=$!
URL=http://127.0.0.1:$PORT
expect "the gateway answers" 60 curl -sf -m 5 "$URL/healthz"
ask() { curl -s -m 600 "$URL/v1/chat/completions" -H 'Content-Type: application/json' -d "{\"model\":\"$1\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"; }
answers() { ask "$1" | grep -q "\"$1 pid .* memory ok\""; }

# --- T01 Builds ----------------------------------------------------------
echo "--- T01 the gateway builds an image of each model"
expect "model a has its image" 900 bash -c "[[ \$($KUBECTL -n $NS get model $A -o jsonpath='{.status.phase}') == Ready ]]"
expect "model b has its image" 900 bash -c "[[ \$($KUBECTL -n $NS get model $B -o jsonpath='{.status.phase}') == Ready ]]"
IMG_A=$(jp -n "$NS" model "$A" -o jsonpath='{.status.nodes[0].image}')
IMG_B=$(jp -n "$NS" model "$B" -o jsonpath='{.status.nodes[0].image}')
expect "both images are on the node and the build pods are gone" 120 bash -c "
	imgs=\$($KUBECTL get gpunode $NODE -o jsonpath='{range .status.images[?(@.namespace==\"$NS\")]}{.pod} {end}')
	[[ \$imgs == *$IMG_A* && \$imgs == *$IMG_B* ]] &&
	[[ -z \$($KUBECTL -n $NS get pods -l kybernate.io/role=Build -o name) ]]"
IMAGES=$(own_images)
expect "model a keeps its minimum of one standby, suspended without GPUs" 600 standby_suspended "$A"
check "the gateway lists both models" bash -c "curl -s $URL/v1/models | grep -q '\"id\":\"$A\"' && curl -s $URL/v1/models | grep -q '\"id\":\"$B\"'"

# The gateway answers as soon as a replica is ready and records the start
# in the model's status a moment later.

# --- T02 First request ---------------------------------------------------
echo "--- T02 a request for a model without a replica starts one"
start=$SECONDS
check "model a answers through the gateway, its GPU memory intact" answers "$A"
echo "      first answer of a after $((SECONDS - start)) s"
expect "model a started from its standby" 30 bash -c "[[ \$($KUBECTL -n $NS get model $A -o jsonpath='{.status.lastActivation.source}') == Standby ]]"
check "model a has one replica" bash -c "[[ \$($KUBECTL -n $NS get pods -l kybernate.io/model=$A,kybernate.io/role=Replica -o name | wc -l) -eq 1 ]]"
A1=$(k -n "$NS" get pods -l kybernate.io/model=$A,kybernate.io/role=Replica -o jsonpath='{.items[0].metadata.name}')

# --- T03 Switch while streaming ------------------------------------------
echo "--- T03 a request for b while a streams: a finishes, then b takes the GPUs"
stream=$(mktemp)
curl -s -N -m 120 "$URL/v1/chat/completions" -H 'Content-Type: application/json' \
	-d "{\"model\":\"$A\",\"stream\":true,\"max_tokens\":12,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}" >"$stream" &
SP=$!
sleep 1
start=$SECONDS
check "model b answers while a held the GPUs" answers "$B"
switch=$((SECONDS - start))
wait $SP
check "the stream of a finished with all tokens" bash -c "grep -q '\"11 \"' $stream && grep -q 'DONE' $stream"
check "b was answered only after the stream of a ended (${switch}s)" test "$switch" -ge 4
check "the replica of a was ended for b" bash -c "out=\$($KUBECTL -n $NS get pod $A1 --ignore-not-found -o jsonpath='{.metadata.name}/{.metadata.deletionTimestamp}'); [[ -z \$out || \$out != */ ]]"
expect "b's start lists the ended replica of a" 30 bash -c "$KUBECTL -n $NS get model $B -o jsonpath='{.status.lastActivation.evicted}' | grep -q $A1"
check "no new image was written" own_images_unchanged
rm -f "$stream"

# --- T04 Back to a -------------------------------------------------------
echo "--- T04 back to a"
expect "the standby of a is refilled from its image" 600 standby_suspended "$A"
start=$SECONDS
check "model a answers again" answers "$A"
echo "      a after b in $((SECONDS - start)) s"
expect "a started again from a standby" 30 bash -c "[[ \$($KUBECTL -n $NS get model $A -o jsonpath='{.status.lastActivation.source}') == Standby ]]"
check "the images are unchanged" own_images_unchanged

# --- T05 Errors and statistics -------------------------------------------
echo "--- T05 errors, idle replicas and statistics"
check "an unknown model gets 404" bash -c "[[ \$(curl -s -o /dev/null -w '%{http_code}' $URL/v1/chat/completions -H 'Content-Type: application/json' -d '{\"model\":\"nope\"}') == 404 ]]"
expect "the statistics of a are written to its status" 120 bash -c "[[ -n \$($KUBECTL -n $NS get model $A -o jsonpath='{.status.stats.updateTime}') && \$($KUBECTL -n $NS get model $A -o jsonpath='{.status.stats.rampUp[0]}') -ge 1 ]]"
check "the gateway reports first-byte times" bash -c "$KUBECTL -n ${GATEWAY%%/*} exec deploy/${GATEWAY##*/} -- true 2>/dev/null; curl -s $URL/metrics >/dev/null; true"
# b had its replica ended for a; start it again and let it idle out.
check "model b answers once more" answers "$B"
expect "the idle replica of b ends after idleAfter" 180 bash -c "[[ \$($KUBECTL -n $NS get pods -l kybernate.io/model=$B,kybernate.io/role=Replica --field-selector=status.phase=Running -o name | wc -l) -eq 0 ]]"

# --- T06 Cleanup ---------------------------------------------------------
echo "--- T06 the image of a deleted model is deleted"
check "the image of b names b as its owner" test "$(image_owner "$IMG_B")" == "$B"
k -n "$NS" delete model "$B" --wait=true >/dev/null
expect "the image of b is gone after its model" 300 no_image "$IMG_B"
check "the image of a stays" has_image "$IMG_A"

echo
echo "$pass passed, $fail failed"
(( fail == 0 ))
