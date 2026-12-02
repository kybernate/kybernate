# Acceptance of phase 8: readiness, minReplicas and actions

Kybernate is installed with its leases, the disk tier and the gateway enabled, see [Models and the gateway](../install/kybernate.md#7-models-and-the-gateway). The dashboard side of phase 8 has its own script in the dashboard repository, `hack/acceptance/phase8.sh`.

## Procedure

```bash
hack/acceptance/phase8.sh <gpu-node-1> <gpu-node-2>
```

The requirements are those of [phase 7](phase-7.md): two nodes with at least `GPUS` GPUs (default 1) and no pods holding them. The script reserves their GPUs, cordons one node for a while in T07, and restores both at the end, also if the test fails.

| Test | What is checked |
| --- | --- |
| T01 | A model with images on both nodes reports in `status.nodes[].readiness` for both nodes a start from `Disk` or `Cache` with the expected seconds. |
| T02 | With `minStandby: 1`, the node of the standby reports `Standby` and is the fastest. |
| T03 | `kybernate.io/wake` starts a replica on the node that was the fastest; the gateway removes the annotation and records a successful `status.lastAction`. |
| T04 | `kybernate.io/end-replica` ends the replica after its running stream has finished with all its tokens. |
| T05 | `minReplicas: 1` starts a replica without a request and keeps it after `idleAfter`; `kybernate.io/end-idle` keeps it, and ending it with `end-replica` is refused. With `minReplicas: 0`, `end-idle` ends it. |
| T06 | With `images: OnDemand`, the second node reports `Build`; `kybernate.io/build-on` builds its image, and afterwards it reports a start from its image. |
| T07 | Two starts on different nodes, the second with the first node cordoned, record start times of their own for both nodes in `status.stats.nodes`. |
