# Acceptance of phase 6: model switching on a node

Kybernate is installed with its leases, the disk tier and the gateway enabled, see [Models and the gateway](../install/kybernate.md#7-models-and-the-gateway).

## Procedure

```bash
hack/acceptance/phase6.sh <gpu-node>
```

Pass the `kubectl` command in `KUBECTL` if it is not `kubectl`, and the gateway's Service in `GATEWAY` if it is not `kybernate-system/kybernate-gateway`. The script reaches the gateway through `kubectl port-forward` and needs `curl`. The node needs at least one GPU and no pods holding them. The script reserves every GPU of the node for the test and restores the previous reservations at the end, also if the test fails.

It creates two models, `<namespace>-a` and `<namespace>-b`, called `a` and `b` below, that each need every GPU of the node, so that one has to end for the other. Their server is a small OpenAI-compatible server in PyTorch: it keeps 1 GiB per GPU in GPU memory, checks on every request that the memory still holds its value, and streams one token every half second when asked to. Model `a` keeps one standby (`minStandby: 1`), model `b` none and ends after 20 seconds without requests. Set `IMAGE` to use another PyTorch image than `pytorch/pytorch:latest`, for example a newer one for GPUs that `latest` does not support yet.

| Test | What is checked |
| --- | --- |
| T01 | The gateway builds an image of each model, both images are on the node and the build pods are gone. Model `a` keeps a standby, suspended without GPUs. `GET /v1/models` lists both models. |
| T02 | A request for `a`, which has no replica, is answered through the gateway with intact GPU memory. The replica started from the standby, as `status.lastActivation` shows. |
| T03 | While `a` streams a response, a request for `b` arrives. The stream of `a` finishes with all its tokens; `b` is answered only afterwards, from its image, and its start lists the ended replica of `a`. No new image is written. |
| T04 | The standby of `a` is refilled from its image. `a` is answered again from a standby; the images are unchanged. |
| T05 | An unknown model gets 404. The statistics of `a` are in its status. `b` starts once more and its replica ends after `idleAfter` without requests. |
| T06 | The image of `b` names `b` as its owner. After `b` is deleted, the node agent deletes its image; the image of `a` stays. |

## Switching real models

The script uses a small server so that it runs anywhere. With an inference server, as planned for the phase, compare the time to the first token on the same hardware with the same model, prompt and engine settings:

1. Create two `Model` resources for vLLM with the same GPU count on a node whose pool holds only that many GPUs, see the example in [A model](../install/kybernate.md#a-model). Wait until both are `Ready`.
2. Request model A through the gateway and measure the time to the first byte. Delete the replica, and repeat while the image is in the page cache, and once more with `minStandby: 1` from a standby.
3. Start a streaming request for A and, during the stream, a request for B. A's stream finishes completely; B answers afterwards; `kubectl get model B -o yaml` shows in `status.lastActivation` the source, the time and the ended replica of A.
4. Request A again. Its start uses the same image as before: `kubectl get gpunode <node> -o yaml` lists no new image.
5. For comparison, measure a cold start of the same vLLM pod without Kybernate's image, from the pod's creation to its first answer.

The metrics `kybernate_gateway_first_byte_seconds`, `kybernate_gateway_queue_seconds` and `kybernate_gateway_activation_seconds` of the gateway show the same times per model.
