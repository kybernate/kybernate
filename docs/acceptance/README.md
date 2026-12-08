# Acceptance

Every phase ends with documented, reproducible acceptance tests on real GPU hardware. The tests are generic: they run on any cluster set up with one of the [installation guides](../install/README.md), with any number of nodes and any NVIDIA GPUs.

| Phase | Tests |
| --- | --- |
| 1 – Ubuntu LTS and K3s | [Phase 1](phase-1.md) |
| 2 – GPU inventory and reservation | [Phase 2](phase-2.md) |
| 3 – Minimal dashboard | [Phase 3](https://github.com/kybernate/dashboard/blob/main/docs/acceptance.md), in the dashboard repository |
| 4 – GPU leases and the warm tier | [Phase 4](phase-4.md) |
| 5 – Cold tier and reusable model snapshots | [Phase 5](phase-5.md) |
| 6 – Model switching on a node | [Phase 6](phase-6.md) |
| 7 – Replicas of a model on several nodes | [Phase 7](phase-7.md) |
| 8 – Dashboard and access | [Phase 8](phase-8.md) |
| 9 – Registry and migration | [Phase 9](phase-9.md) |

Every test runs on every supported Kubernetes distribution. The scripts know nothing of a distribution except where they look at a node itself: `host-check.sh` takes the distribution as its argument or detects it, with the paths from [`distributions.sh`](../../hack/acceptance/distributions.sh). A new distribution therefore needs no new tests, only its paths there and a run of all phases on it.

## Automated tests

| Script | Where it runs | What it covers |
| --- | --- | --- |
| [`hack/acceptance/host-check.sh`](../../hack/acceptance/host-check.sh) `[distribution]` | on every node, as root | the checklists of the host prerequisites and the guide of the distribution, including containerd's runtime handlers, read only |
| [`hack/acceptance/run.sh`](../../hack/acceptance/run.sh) `<phases> <node-1> [<node-2>]` | against the cluster, with `kubectl` | runs the scripts of several phases one after another, for example `2-9`; phases that need two GPU nodes are skipped with one |
| [`hack/acceptance/phase2.sh`](../../hack/acceptance/phase2.sh) | against the cluster, with `kubectl` | allocations, reservations, enforcement, admission policy and roles on one GPU node |
| [`hack/acceptance/phase4.sh`](../../hack/acceptance/phase4.sh) | against the cluster, with `kubectl` | leases, suspend and resume, waiting, migration, GPU sets and a node agent restart on one GPU node |
| [`hack/acceptance/phase5.sh`](../../hack/acceptance/phase5.sh) | against the cluster, with `kubectl` | the disk tier: to disk and back, workloads launched as a `cuda-checkpoint` job, standbys restored from an image onto other GPUs, image cleanup |
| [`hack/acceptance/phase6.sh`](../../hack/acceptance/phase6.sh) | against the cluster, with `kubectl` and `curl` | models and the gateway: builds, standbys, starts on demand, switching between two models while one streams, idle replicas |
| [`hack/acceptance/phase7.sh`](../../hack/acceptance/phase7.sh), [`phase8.sh`](../../hack/acceptance/phase8.sh), [`phase9.sh`](../../hack/acceptance/phase9.sh) | against the cluster, with two GPU nodes | replicas on several nodes, readiness and actions, registry and migration |
| [`hack/e2e/chart.sh`](../../hack/e2e/chart.sh) | in CI on k3d (`k3s`) and kind (`kubeadm`), without GPUs | installation, CRD fields, admission policies including the optional ones, uninstall and reinstall |

Set `KUBECTL` for distributions whose kubectl has another name, for example `KUBECTL="sudo k3s kubectl"` or `KUBECTL="k0s kubectl"`.

Tests that need special hardware, such as NVLink or MIG, run only where that hardware exists. Their logic is also covered by unit tests.
