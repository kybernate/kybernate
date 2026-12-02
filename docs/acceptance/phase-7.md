# Acceptance of phase 7: models on several nodes

Kybernate is installed with its leases, the disk tier and the gateway enabled, see [Models and the gateway](../install/kybernate.md#7-models-and-the-gateway).

## Procedure

```bash
hack/acceptance/phase7.sh <gpu-node-1> <gpu-node-2>
```

Pass the `kubectl` command in `KUBECTL` if it is not `kubectl`, and the gateway's Service in `GATEWAY` if it is not `kybernate-system/kybernate-gateway`. The script reaches the gateway through `kubectl port-forward` and needs `curl`.

Both nodes need at least `GPUS` GPUs (default 1) and no pods holding them. They need not have the same GPUs, CPUs or drivers, because every node builds its own image. The script reserves every GPU of both nodes for the test and restores the previous reservations at the end, also if the test fails. It cordons the first node during T05 and uncordons it again, also on failure.

The server is the small OpenAI-compatible server of phase 6. Every model of the script has both nodes in `placement.nodeNames`, `requestsPerReplica: 1`, `maxReplicas: 2` and `idleAfter: 30s`, so that two streaming requests at once need two replicas. Set `IMAGE` to use another PyTorch image than `pytorch/pytorch:latest`.

| Test | What is checked |
| --- | --- |
| T01 | With `images: Everywhere`, each node builds its own image of the model, under its own name, and reports it in its `GPUNode`. The build pods are gone afterwards. |
| T02 | Under load, two streams at once, the model runs one replica on each node. All answers come with intact GPU memory, and the `GPUWorkload`s of the replicas run on both nodes. |
| T03 | The replica on the first node is deleted. The model answers on, a second replica starts again while the load lasts, and the images of both nodes are unchanged. |
| T04 | With `images: OnDemand` and `maxReplicasPerNode: 1`, only one node builds an image; the other is `Pending` in `status.nodes`. The first replica runs on the node with the image. Under load, the second node builds its image, and then one replica runs on each node. |
| T05 | With the first node cordoned, the model reports it as `Unavailable`, and a new replica starts on the second node. After uncordoning, the first node is `Ready` again. |
| T06 | With `minStandby: 2` on two nodes, one standby waits on each node. A request is answered from a standby, and `status.lastActivation` names the node. |
| T07 | After the model is deleted, the node agents delete its images on both nodes. |

`hack/acceptance/phase6.sh` checks that a model on one node, with `nodeName`, works as before.

## Real models on two nodes

With an inference server, measure on two nodes:

1. Create a `Model` for vLLM with both nodes in `placement.nodeNames` and `images: Everywhere`, see the example in [A model](../install/kybernate.md#a-model). Wait until `status.nodes` shows both nodes `Ready`; `status.stats.buildSeconds` is the mean time of a build.
2. Send enough concurrent requests that one replica is not enough. Measure the time to the first byte of the second replica on the other node, from a standby and from the image.
3. Compare the throughput with one and with two replicas.
