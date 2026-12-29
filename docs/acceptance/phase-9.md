# Acceptance of phase 9: registry and migration

Kybernate is installed with its leases, the disk tier, the gateway and a registry, see [The registry and migration](../install/kybernate.md#8-the-registry-and-migration). The registry must allow deletes.

## Procedure

```bash
hack/acceptance/phase9.sh <gpu-node-a> <gpu-node-b>
```

The requirements are those of [phase 7](phase-7.md): two nodes with at least `GPUS` GPUs (default 1) and no pods holding them. The script reserves their GPUs and restores them at the end, also if the test fails. `REGISTRY` is the repository from the chart's values; the script reads it from the gateway when it is not set.

The two nodes may have the same profile or different ones. With different profiles, node B builds its own image in T04. With the same profile, node B fetches the image of node A. A test cluster without two nodes of the same profile can only verify fetching and migration onto the same node.

| Test | What is checked |
| --- | --- |
| T01 | Both GPUNodes report a complete profile with a hash. |
| T02 | After the build on A, A's image is in the registry under the profile of A: `status.images[].registry` and a successful `Push` in `status.transfers`. |
| T03 | The model is deleted and created again with the same template. A fetches its image from the registry instead of building it: `imageSource: Registry`, a `Fetch` in `status.transfers`, no build pod, and a replica answers correctly. |
| T04 | B is added to the placement with `images: Everywhere`. With another profile it builds its own image (`imageSource: Build`) and pushes it under its profile. With the same profile it fetches A's. |
| T05 | A file of A's image in the registry is corrupted, the image on A is deleted and the model is created again. The fetch fails on the digest, the image never appears on A's disk, and A builds instead. |
| T06 | A new template: once it is ready, the tags of the older template are gone from the registry. |
| T07 | A counter workload, whose state lives in GPU memory, is exported (`Exported`, reference, digest, Lease). A new pod with `kybernate.io/migrate-from` continues it: the counter goes on from where it stood, `status.migratedFrom` is set, and the artifact is deleted from the registry. |
| T08 | Fencing: the old pod cannot run again (`takenBy` names the new pod), and a third pod with `migrate-from` does not start. When the container of the new pod restarts, it starts fresh. After the new pod is deleted, the old pod still does not run. |
| T09 | An export nobody took is cancelled: the workload goes back to `Running` and keeps counting. Its own pod holds the Lease, which goes with the pod. |
| T10 | A StatefulSet pod with `kybernate.io/migrate-from: self` is exported and deleted. The pod the StatefulSet creates continues its count. |
