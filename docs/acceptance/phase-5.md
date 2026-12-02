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

The kept image of T05 stays on the node until the script deletes its namespace; then the node agent deletes it, see [Kept images](../install/kybernate.md#kept-images).

## Build and restore a model

The script tests the disk tier with small PyTorch workloads. This part takes a real inference server through the build and two restores, as planned for the phase. It needs a vLLM image and a model, and shell access to the GPU node for the checksums.

1. Start vLLM as a Kybernate pod with `kybernate.io/keep-image: "true"`, the readiness gate `kybernate.io/gpu-ready` and its internal sockets on loopback, see [Start pods from an image](../install/kybernate.md#start-pods-from-an-image). With tensor parallelism, request two or more GPUs.
2. Run `kybernate-build` as a Job, see [Build an image](../install/kybernate.md#build-an-image). It must complete, and its log shows the warm-up and the image.
3. Delete the build pod. On the node, record the checksums of the image files, without the CRIU logs:

   ```bash
   cd <imageDir>/<namespace>/<pod>/<container>
   find . -type f ! -name '*.log' | sort | xargs sha256sum > /tmp/image.sha256
   ```

4. Start a pod with `kybernate.io/restore-from: <pod>` and otherwise the same spec. It becomes ready, has its own UID and lease, and answers a fixed request like the original server. Delete it and repeat with a second pod.
5. Compare the checksums: `sha256sum -c /tmp/image.sha256` reports every file as `OK`.
