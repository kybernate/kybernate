# Acceptance of phase 5: the disk tier

Kybernate is installed with its leases and the disk tier enabled, and the RuntimeClass `kybernate` uses Kybernate's containerd shim, see [The disk tier](../install/kybernate.md#6-the-disk-tier).

## Procedure

```bash
hack/acceptance/phase5.sh <gpu-node>
```

Pass the `kubectl` command in `KUBECTL` if it is not `kubectl`, for example `KUBECTL="sudo k3s kubectl"` on a K3s server. The node needs at least two GPUs and no pods holding them. The script reserves every GPU of the node for the test and restores the previous reservations at the end, also if the test fails. It runs PyTorch pods: each keeps 1 GiB per GPU in GPU memory and checks after every step that the memory still holds the expected value, so a checkpoint that loses or corrupts GPU memory shows up. The pods list the condition `kybernate.io/gpu-ready` as a readiness gate. Set `IMAGE` to use another PyTorch image than `pytorch/pytorch:latest`.

| Test | What is checked |
| --- | --- |
| T01 | The RuntimeClass `kybernate` uses the handler `kybernate`, and the `GPUNode` reports the use of the tiers. |
| T02 | A running workload is written to disk: its `GPUWorkload` is `Disk` with the park time, it holds no GPU, the `GPUNode` lists its image, the pod is not ready and still `Running` without restarts. Set to `Running`, it is read back and resumed, its counter continues correctly, and the pod is ready again. |
| T03 | A workload on disk is read back to `Suspended` and resumes from there. |
| T04 | A workload with two GPUs and one process per GPU, which the node agent launches as a `cuda-checkpoint` job, goes to disk and back in the same container. Both processes continue correctly. |
| T05 | A pod restored from the image of another pod, with `kybernate.io/standby`, stays `Suspended` without a GPU and is not ready. While another pod holds a GPU, it resumes on a free GPU and continues the counter of the original pod correctly. |
| T06 | An image with `kybernate.io/keep-image` stays after its pod is deleted. The image of a pod without it is deleted with the pod. |

The script leaves the kept image of T05 on the node; it prints its path.
