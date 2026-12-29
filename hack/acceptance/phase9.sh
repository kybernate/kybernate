#!/usr/bin/env bash
# Acceptance tests of phase 9 (registry and migration) on a real GPU cluster
# with Kybernate installed, its leases, the disk tier, the gateway and a
# registry enabled.
#
#   hack/acceptance/phase9.sh <gpu-node-a> <gpu-node-b>
#
# Both nodes need at least GPUS GPUs and no pods holding them. The script
# reserves all their GPUs for the test and restores the previous
# reservations at the end, also when it fails. The nodes may have the same
# profile or different ones; T04 checks what follows from it. The model
# server is the small OpenAI-compatible server of phase6.sh, the stateful
# workload a counter that keeps its count in GPU memory.
#
# A helper pod in the test namespace talks to the registry: it lists tags
# and, for T05, changes a layer of an image so that it no longer matches its
# manifest. The registry must be reachable from pods and allow deletes.
#
# Environment:
#   KUBECTL    kubectl command, for example "sudo k3s kubectl" (default kubectl)
#   NS         namespace for the test (default kybernate-acceptance-9)
#   IMAGE      PyTorch image with CUDA (default: the newest runtime image of pytorch/pytorch)
#   GPUS       GPUs per replica (default 1)
#   GATEWAY    namespace/deployment and service of the gateway (default kybernate-system/kybernate-gateway)
#   REGISTRY   repository of the registry; read from the gateway if not set
#   REGISTRY_SCHEME  http or https; http if the gateway talks plain HTTP
set -uo pipefail

NA=${1:?usage: $0 <gpu-node-a> <gpu-node-b>}
NB=${2:?usage: $0 <gpu-node-a> <gpu-node-b>}
KUBECTL=${KUBECTL:-kubectl}
NS=${NS:-kybernate-acceptance-9}
latest_pytorch_image() { # the tag latest of pytorch/pytorch is years old
	curl -fsSL 'https://hub.docker.com/v2/repositories/pytorch/pytorch/tags?page_size=100&ordering=last_updated&name=-runtime' |
		grep -oE '"name": *"[0-9]+\.[0-9]+\.[0-9]+-cuda[0-9.]+-cudnn[0-9]+-runtime"' | cut -d'"' -f4 | sort -V | tail -1
}
IMAGE=${IMAGE:-pytorch/pytorch:$(latest_pytorch_image)}
[[ "$IMAGE" == *: ]] && { echo "cannot find a PyTorch image, set IMAGE" >&2; exit 2; }
GPUS=${GPUS:-1}
GATEWAY=${GATEWAY:-kybernate-system/kybernate-gateway}
PORT=${PORT:-18089}
M=$NS-m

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

args=$(jp -n "${GATEWAY%%/*}" deployment "${GATEWAY##*/}" -o jsonpath='{.spec.template.spec.containers[0].args}')
if [[ -z ${REGISTRY:-} ]]; then
	REGISTRY=$(grep -o -- '--registry=[^",]*' <<<"$args" | head -1 | cut -d= -f2)
fi
if [[ -z $REGISTRY ]]; then echo "no registry: set REGISTRY or enable it in the chart" >&2; exit 2; fi
if [[ -z ${REGISTRY_SCHEME:-} ]]; then
	REGISTRY_SCHEME=https
	grep -q -- '--registry-plain-http' <<<"$args" && REGISTRY_SCHEME=http
fi
REG_HOST=${REGISTRY%%/*} REG_PATH=${REGISTRY#*/}

profile()   { jp gpunode "$1" -o jsonpath='{.status.profile.hash}'; }
complete()  { [[ $(jp gpunode "$1" -o jsonpath='{.status.profile.complete}') == true && -n $(profile "$1") ]]; }
node_phase()  { jp -n "$NS" model "$M" -o jsonpath="{.status.nodes[?(@.name==\"$1\")].phase}"; }
node_image()  { jp -n "$NS" model "$M" -o jsonpath="{.status.nodes[?(@.name==\"$1\")].image}"; }
node_source() { jp -n "$NS" model "$M" -o jsonpath="{.status.nodes[?(@.name==\"$1\")].imageSource}"; }
ready_on()  { [[ $(node_phase "$1") == Ready ]]; }
source_is() { [[ $(node_source "$1") == "$2" ]]; }
image_ref() { # image_ref <node> <image>: the registry reference of an image on the node
	jp gpunode "$1" -o jsonpath="{.status.images[?(@.pod==\"$2\")].registry.reference}"
}
pushed()    { [[ $(image_ref "$1" "$(node_image "$1")") == *":$(jp -n "$NS" model "$M" -o jsonpath='{.status.templateHash}')-$(profile "$1")" ]]; }
transfer()  { # transfer <node> <direction> <pod or end of reference>: the phase of the newest such transfer
	jp gpunode "$1" -o json | python3 -c "
import json, sys
for t in json.load(sys.stdin).get('status', {}).get('transfers') or []:
    if t.get('direction') == '$2' and (t.get('pod') == '$3' or t.get('reference', '').endswith('$3')):
        print(t.get('phase')); break" 2>/dev/null
}
transfer_is() { [[ $(transfer "$1" "$2" "$3") == "$4" ]]; }
builds()    { k -n "$NS" get pods -l "kybernate.io/model=$M,kybernate.io/role=Build" -o name 2>/dev/null | grep -c .; }

# --- Preparation ---------------------------------------------------------
declare -A PREVIOUS
for n in "$NA" "$NB"; do
	count=$(jp gpunode "$n" -o jsonpath='{.status.gpuCount}')
	if [[ -z $count || $count -lt $GPUS ]]; then echo "node $n has no GPUNode with $GPUS GPUs" >&2; exit 2; fi
	PREVIOUS[$n]=$(jp gpunode "$n" -o jsonpath='{.spec.reservedGPUs}')
done
stop_load() { local p; for p in $(jobs -p); do [[ $p == "${PF:-}" ]] || kill "$p" 2>/dev/null; done; }
cleanup() {
	stop_load
	if [[ -n ${PF:-} ]]; then kill "$PF" 2>/dev/null; pkill -f "port-forward svc/${GATEWAY##*/} $PORT:80" 2>/dev/null; fi
	k delete namespace "$NS" --wait=true >/dev/null 2>&1
	for n in "$NA" "$NB"; do
		k patch gpunode "$n" --type merge -p "{\"spec\":{\"reservedGPUs\":${PREVIOUS[$n]:-[]}}}" >/dev/null 2>&1
	done
}
trap cleanup EXIT
trap 'exit 130' INT TERM
for n in "$NA" "$NB"; do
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
    import json, os, torch
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    name = os.environ["MODEL"]
    n = torch.cuda.device_count()
    mem = [torch.full((256 * 1024 * 1024,), 7.0, device=f"cuda:{i}") for i in range(n)]
    def healthy():
        return all(float(t.sum()) == 7.0 * t.numel() for t in mem)
    class H(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"
        def log_message(self, *a): pass
        def reply(self, code, obj):
            b = json.dumps(obj).encode()
            self.send_response(code); self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(b))); self.end_headers(); self.wfile.write(b)
        def do_GET(self):
            if self.path == "/health": return self.reply(200, {})
            if self.path == "/v1/models": return self.reply(200, {"data": [{"id": name}]})
            self.reply(404, {})
        def do_POST(self):
            req = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
            if req.get("model") != name: return self.reply(404, {"error": {"message": "unknown model"}})
            text = f"{name} pid {os.getpid()} gpus {n} memory {'ok' if healthy() else 'CORRUPT'}"
            self.reply(200, {"model": name, "choices": [{"message": {"role": "assistant", "content": text}}]})
    ThreadingHTTPServer(("0.0.0.0", 8000), H).serve_forever()
  counter.py: |
    # A stateful workload: a count in GPU memory, next to 1 GiB whose value
    # is checked. Every POST /inc adds one and answers the count, POST /exit
    # ends the process.
    import json, os, torch
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    count = torch.zeros(1, dtype=torch.int64, device="cuda:0")
    mem = torch.full((256 * 1024 * 1024,), 3.0, device="cuda:0")
    class H(BaseHTTPRequestHandler):
        def log_message(self, *a): pass
        def reply(self, obj):
            b = json.dumps(obj).encode()
            self.send_response(200); self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(b))); self.send_header("Connection", "close")
            self.end_headers(); self.wfile.write(b)
        def do_GET(self):
            self.reply({})
        def do_POST(self):
            if self.path == "/exit": os._exit(1)
            count.add_(1)
            self.reply({"count": int(count.item()), "memory": "ok" if float(mem.sum()) == 3.0 * mem.numel() else "CORRUPT"})
    ThreadingHTTPServer(("0.0.0.0", 8000), H).serve_forever()
  registry.py: |
    # Talks to the registry: tags <repository>; break <repository:tag>,
    # which declares the largest layer of an image one byte longer than it
    # is, so that the image no longer matches its manifest; save and restore
    # <repository:tag>, which keep the manifest of an image in the pod and
    # push it again, as if another cluster had pushed the image.
    import json, os, sys, urllib.request
    base = os.environ["REG_URL"]
    def call(method, path, body=None, headers={}):
        req = urllib.request.Request(base + path, data=body, method=method, headers=headers)
        try:
            with urllib.request.urlopen(req) as r: return r.status, r.read(), dict(r.headers)
        except urllib.error.HTTPError as e: return e.code, e.read(), dict(e.headers)
    cmd, arg = sys.argv[1], sys.argv[2]
    if cmd == "tags":
        code, body, _ = call("GET", f"/v2/{arg}/tags/list")
        print(" ".join(json.loads(body).get("tags") or []) if code == 200 else "")
    elif cmd == "break":
        repo, tag = arg.rsplit(":", 1)
        mt = "application/vnd.oci.image.manifest.v1+json"
        code, body, _ = call("GET", f"/v2/{repo}/manifests/{tag}", headers={"Accept": mt})
        m = json.loads(body)
        big = max(m["layers"], key=lambda l: l["size"])
        big["size"] += 1
        code, body, _ = call("PUT", f"/v2/{repo}/manifests/{tag}", json.dumps(m).encode(), {"Content-Type": mt})
        print(code)
    elif cmd in ("save", "restore"):
        repo, tag = arg.rsplit(":", 1)
        mt = "application/vnd.oci.image.manifest.v1+json"
        f = "/tmp/manifest-" + tag
        if cmd == "save":
            code, body, _ = call("GET", f"/v2/{repo}/manifests/{tag}", headers={"Accept": mt})
            if code == 200:
                open(f, "wb").write(body)
        else:
            code, body, _ = call("PUT", f"/v2/{repo}/manifests/{tag}", open(f, "rb").read(), {"Content-Type": mt})
        print(code)
    elif cmd == "call":
        with urllib.request.urlopen(urllib.request.Request(arg, data=b"{}", method="POST"), timeout=60) as r:
            print(r.read().decode())
    elif cmd == "get":
        with urllib.request.urlopen(arg, timeout=5) as r:
            print(r.status)
EOF
k -n "$NS" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: { name: tool }
spec:
  containers:
    - name: tool
      image: $IMAGE
      command: ["sleep", "infinity"]
      env: [{ name: REG_URL, value: "$REGISTRY_SCHEME://$REG_HOST" }]
      volumeMounts: [{ name: srv, mountPath: /srv }]
  volumes: [{ name: srv, configMap: { name: server } }]
EOF
tool() { k -n "$NS" exec tool -- python /srv/registry.py "$@" 2>/dev/null; }
tags() { tool tags "$REG_PATH/models/$NS/$M"; }

model() { # model <nodes> <images> <env value>
	k -n "$NS" apply -f - >/dev/null <<EOF
apiVersion: kybernate.io/v1alpha1
kind: Model
metadata: { name: $M }
spec:
  placement:
    nodeNames: [$1]
    images: $2
  port: 8000
  idleAfter: 30s
  maxReplicas: 1
  build: { inputTokens: [16], requests: 2, concurrency: 2, outputTokens: 2 }
  template:
    spec:
      runtimeClassName: kybernate
      containers:
        - name: server
          image: $IMAGE
          command: ["python", "-u", "/srv/server.py"]
          env: [{ name: MODEL, value: "$M" }, { name: VARIANT, value: "$3" }]
          readinessProbe: { httpGet: { path: /health, port: 8000 }, periodSeconds: 1 }
          resources: { limits: { kybernate.io/gpu: $GPUS } }
          volumeMounts: [{ name: srv, mountPath: /srv }]
      volumes: [{ name: srv, configMap: { name: server } }]
EOF
}

( while true; do k -n "${GATEWAY%%/*}" port-forward "svc/${GATEWAY##*/}" "$PORT:80" >/dev/null 2>&1; sleep 1; done ) &
PF=$!
URL=http://127.0.0.1:$PORT
expect "the gateway answers" 60 curl -sf -m 5 "$URL/healthz"
tool_ready() { [[ $(jp -n "$NS" pod tool -o jsonpath='{.status.phase}') == Running ]]; }
expect "the helper pod runs" 600 tool_ready
answers() { curl -s -m 900 "$URL/v1/chat/completions" -H 'Content-Type: application/json' \
	-d "{\"model\":\"$M\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}" | grep -q "\"$M pid .* memory ok\""; }

# --- T01 Profiles ------------------------------------------------------------
echo "--- T01 every node reports its profile"
expect "$NA reports a complete profile" 120 complete "$NA"
expect "$NB reports a complete profile" 120 complete "$NB"
PA=$(profile "$NA") PB=$(profile "$NB")
echo "      profiles: $NA $PA, $NB $PB"

# --- T02 Push after the build --------------------------------------------------
echo "--- T02 after the build, the image of $NA goes to the registry"
model "$NA" OnDemand one
expect "$NA has an image" 900 ready_on "$NA"
check "$NA built it" source_is "$NA" Build
expect "the image of $NA is in the registry under its profile" 600 pushed "$NA"
IMG=$(node_image "$NA")
check "the push succeeded" transfer_is "$NA" Push "$IMG" Succeeded
HASH1=$(jp -n "$NS" model "$M" -o jsonpath='{.status.templateHash}')
has_tag() { [[ " $(tags) " == *" $1 "* ]]; }
check "the registry lists the tag $HASH1-$PA" has_tag "$HASH1-$PA"

# --- T03 Fetch instead of build ---------------------------------------------
echo "--- T03 the model created again: $NA fetches its image instead of building"
# The gateway deletes the images of a deleted model from the registry. The
# manifest is kept and pushed again afterwards, as if another cluster had
# pushed the image; its files stay in the registry until a garbage collection.
saved() { [[ $(tool save "$REG_PATH/models/$NS/$M:$HASH1-$PA") == 200 ]]; }
check "the manifest of the image is saved" saved
k -n "$NS" delete model "$M" --wait=true >/dev/null
no_tags() { [[ -z $(tags) ]]; }
expect "the gateway deletes the images of the deleted model" 120 no_tags
restored() { [[ $(tool restore "$REG_PATH/models/$NS/$M:$HASH1-$PA") == 201 ]]; }
check "the image is pushed again" restored
model "$NA" OnDemand one
seen_build=0
fetched_ready() { (( $(builds) == 0 )) || seen_build=1; ready_on "$NA"; }
expect "$NA has an image again" 900 fetched_ready
check "it came from the registry" source_is "$NA" Registry
check "no build pod was created" test "$seen_build" = 0
check "the fetch succeeded" transfer_is "$NA" Fetch "$(node_image "$NA")" Succeeded
check "a replica answers, its GPU memory intact" answers

# --- T04 A second node ------------------------------------------------------
echo "--- T04 $NB joins the placement"
model "$NA, $NB" Everywhere one
expect "$NB has an image" 900 ready_on "$NB"
if [[ $PA == "$PB" ]]; then
	check "$NB has the profile of $NA and fetched the image" source_is "$NB" Registry
else
	check "$NB has another profile and built its own image" source_is "$NB" Build
	expect "the image of $NB is in the registry under its profile" 600 pushed "$NB"
fi

# --- T05 A broken image -----------------------------------------------------
echo "--- T05 an image that no longer matches its manifest is never used"
check "the manifest of the image is saved" saved
k -n "$NS" delete model "$M" --wait=true >/dev/null
expect "the gateway deletes the images of the deleted model" 120 no_tags
check "the image is pushed again" restored
broken() { [[ $(tool break "$REG_PATH/models/$NS/$M:$HASH1-$PA") == 201 ]]; }
check "a layer of the image of $NA is changed in the registry" broken
model "$NA" OnDemand one
UID5=$(jp -n "$NS" model "$M" -o jsonpath='{.metadata.uid}' | cut -c1-5)
# Only a fetch for this model counts, not one of an earlier run.
fetch_failed() {
	jp gpunode "$NA" -o json | python3 -c "
import json, sys
ts = json.load(sys.stdin).get('status', {}).get('transfers') or []
sys.exit(not any(t.get('direction') == 'Fetch' and t.get('phase') == 'Failed' and '-$UID5-' in t.get('pod', '') for t in ts))" 2>/dev/null
}
expect "the fetch fails" 600 fetch_failed
expect "$NA builds instead and is ready" 900 ready_on "$NA"
check "the image was built" source_is "$NA" Build
check "a replica answers, its GPU memory intact" answers
replaced() { [[ $(transfer "$NA" Push "$(node_image "$NA")") == Succeeded ]]; }
expect "$NA replaces the broken image in the registry" 600 replaced

# --- T06 Older templates ----------------------------------------------------
echo "--- T06 a new template: the images of the older one leave the registry"
model "$NA" OnDemand two
new_ready() { ready_on "$NA" && [[ $(jp -n "$NS" model "$M" -o jsonpath="{.status.nodes[?(@.name==\"$NA\")].templateHash}") != "$HASH1" ]]; }
expect "$NA has an image of the new template" 900 new_ready
old_gone() { [[ -n $(tags) && " $(tags) " != *" $HASH1-"* ]]; }
expect "the tags of the older template are gone" 600 old_gone
k -n "$NS" delete model "$M" --wait=true >/dev/null

# --- T07 Migration ----------------------------------------------------------
echo "--- T07 a stateful workload moves to a new pod"
counter_pod() { # counter_pod <name> [<migrate-from>]
	local ann=""
	[[ -n ${2:-} ]] && ann="annotations: { kybernate.io/migrate-from: \"$2\" }"
	k -n "$NS" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: { name: $1, $ann }
spec:
  runtimeClassName: kybernate
  nodeSelector: { kubernetes.io/hostname: $NA }
  containers:
    - name: counter
      image: $IMAGE
      command: ["python", "-u", "/srv/counter.py"]
      resources: { limits: { kybernate.io/gpu: 1 } }
      volumeMounts: [{ name: srv, mountPath: /srv }]
  volumes: [{ name: srv, configMap: { name: server } }]
EOF
}
phase_of() { jp -n "$NS" gpuworkload "$1" -o jsonpath='{.status.phase}'; }
phase_is() { [[ $(phase_of "$1") == "$2" ]]; }
inc() { tool call "http://$(jp -n "$NS" pod "$1" -o jsonpath='{.status.podIP}'):8000/inc"; }
# serves <pod>: the counter answers, its CUDA state set up
serves() { phase_is "$1" Running && [[ $(tool get "http://$(jp -n "$NS" pod "$1" -o jsonpath='{.status.podIP}'):8000/") == 200 ]]; }
count_is() { local r; r=$(inc "$1"); [[ $r == *"\"count\": $2,"* && $r == *'"memory": "ok"'* ]]; }
state() { k -n "$NS" patch gpuworkload "$1" --type merge -p "{\"spec\":{\"state\":\"$2\"}}" >/dev/null; }

counter_pod one
expect "the counter runs" 600 serves one
check "it counts 1" count_is one 1
check "it counts 2" count_is one 2
state one Exported
expect "the counter is exported" 600 phase_is one Exported
check "the export names its artifact" test -n "$(jp -n "$NS" gpuworkload one -o jsonpath='{.status.export.digest}')"
check "a Lease records the export" jp -n "$NS" lease kybernate-migration-one
counter_pod two one
expect "the new pod continues the counter" 900 serves two
check "it counts on: 3" count_is two 3
check "it names its source" test "$(jp -n "$NS" gpuworkload two -o jsonpath='{.status.migratedFrom}')" = "$NS/one"
no_artifact() { [[ -z $(tool tags "$REG_PATH/workloads/$NS/one") ]]; }
expect "the artifact leaves the registry" 120 no_artifact

# --- T08 Fencing ------------------------------------------------------------
echo "--- T08 the old pod and a third pod are fenced off"
state one Running
sleep 10
check "the old pod stays exported" phase_is one Exported
check "it names the pod that took it" test "$(jp -n "$NS" gpuworkload one -o jsonpath='{.status.export.takenBy}')" = "$NS/two"
counter_pod three one
sleep 30
check "a third pod does not start" test "$(jp -n "$NS" pod three -o jsonpath='{.status.containerStatuses[0].state.running}')" = ""
check "the second pod still counts: 4" count_is two 4
k -n "$NS" delete pod three --wait=true >/dev/null
tool call "http://$(jp -n "$NS" pod two -o jsonpath='{.status.podIP}'):8000/exit" >/dev/null
restarted() { [[ $(jp -n "$NS" pod two -o jsonpath='{.status.containerStatuses[0].restartCount}') == 1 ]]; }
expect "the container of the second pod restarts" 120 restarted
expect "it runs again" 300 serves two
check "it started fresh and counts 1, the used export is not restored again" count_is two 1
k -n "$NS" delete pod two --wait=true >/dev/null
state one Suspended
sleep 5
state one Running
sleep 10
check "the old pod stays exported after the second one is gone" phase_is one Exported
k -n "$NS" delete pod one --wait=true >/dev/null

# --- T09 Cancel -------------------------------------------------------------
echo "--- T09 an export nobody took goes back"
counter_pod four
expect "the counter runs" 600 serves four
check "it counts 1" count_is four 1
state four Exported
expect "it is exported" 600 phase_is four Exported
state four Running
expect "it runs again in its pod" 300 serves four
check "it counts on: 2" count_is four 2
own_lease() { [[ $(jp -n "$NS" lease kybernate-migration-four -o jsonpath='{.spec.holderIdentity}') == $(jp -n "$NS" pod four -o jsonpath='{.metadata.uid}') ]]; }
check "its own pod holds the Lease" own_lease
k -n "$NS" delete pod four --wait=true >/dev/null
no_lease() { ! jp -n "$NS" lease kybernate-migration-four | grep -q .; }
expect "the Lease goes with the pod" 120 no_lease

# --- T10 StatefulSet --------------------------------------------------------
echo "--- T10 a StatefulSet pod continues the export of its predecessor"
k -n "$NS" apply -f - >/dev/null <<EOF
apiVersion: apps/v1
kind: StatefulSet
metadata: { name: db }
spec:
  serviceName: db
  replicas: 1
  selector: { matchLabels: { app: db } }
  template:
    metadata:
      labels: { app: db }
      annotations: { kybernate.io/migrate-from: self }
    spec:
      runtimeClassName: kybernate
      nodeSelector: { kubernetes.io/hostname: $NA }
      containers:
        - name: counter
          image: $IMAGE
          command: ["python", "-u", "/srv/counter.py"]
          resources: { limits: { kybernate.io/gpu: 1 } }
          volumeMounts: [{ name: srv, mountPath: /srv }]
      volumes: [{ name: srv, configMap: { name: server } }]
EOF
expect "db-0 runs fresh" 600 serves db-0
check "it counts 1" count_is db-0 1
check "it counts 2" count_is db-0 2
state db-0 Exported
expect "db-0 is exported" 600 phase_is db-0 Exported
uid=$(jp -n "$NS" pod db-0 -o jsonpath='{.metadata.uid}')
k -n "$NS" delete pod db-0 --wait=true >/dev/null
recreated() { [[ $(jp -n "$NS" pod db-0 -o jsonpath='{.metadata.uid}') != "$uid" ]] && serves db-0; }
expect "the new db-0 continues the counter" 900 recreated
check "it counts on: 3" count_is db-0 3

echo
echo "$pass passed, $fail failed"
(( fail == 0 ))
