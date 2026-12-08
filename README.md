<p align="center">
  <img src="docs/assets/kybernate-logo-light.svg" alt="Kybernate" width="520">
</p>

<p align="center">
  <strong>Hibernate GPU workloads on Kubernetes. Resume models in seconds instead of cold-starting them.</strong><br>
  <a href="https://kybernate.io">kybernate.io</a> ·
  <a href="LICENSE">Apache 2.0</a> ·
  by <a href="https://cloudcourse.de">CloudCourse GmbH</a>
</p>

# Kybernate

Kybernate lets many inference models share the same NVIDIA GPUs. An idle model is not stopped. It is frozen together with its GPU state and parked in RAM or on the node's local storage. When a request for it arrives, the fully initialized process is resumed, without image pulls, weight loading, kernel compilation or CUDA graph capture.

## Why

Serving several models on a fixed set of GPUs means switching between them. With today's tooling every switch is a cold start:

1. Schedule the pod and pull the image.
2. Start the container.
3. Load the weights into VRAM.
4. Compile kernels and capture CUDA graphs.
5. Profile the KV cache.

That takes minutes. Kybernate skips all of it by keeping the warmed-up process around.

## The idea: hot, warm, cold

The three layers in the Kybernate logo stand for the temperature of a model's state:

| Layer | Temperature | Where the state lives | What it costs |
| --- | --- | --- | --- |
| red | **hot** | VRAM, the model is serving | GPUs are held |
| orange | **warm** | host RAM, CUDA state checkpointed via `cuda-checkpoint` | GPUs are free, resume in seconds |
| blue | **cold** | the node's disk, process tree dumped via CRIU | GPUs and RAM are free, resume without a cold start |

The moon is the hibernation that moves a model between these tiers.

## How it works

Kybernate is a Kubernetes extension made of several cooperating components:

```mermaid
flowchart TB
    clients["Clients<br/>OpenAI-compatible API"]
    admin["kubectl · GitOps"]

    subgraph cluster["Kubernetes cluster"]
        direction TB

        subgraph control["Control plane"]
            direction LR
            api["kube-apiserver"]
            operator["Kybernate operator<br/>CRDs: GPU pools · models · policies"]
        end

        proxy["Kybernate proxy<br/>queue · routing · wake-up"]
        dashboard["Kybernate dashboard<br/>optional, separate repo"]

        subgraph node["Every GPU node"]
            direction TB
            agent["Node agent<br/>inventory · reservation · leases"]
            deviceplugin["Device plugin"]

            subgraph runtime["containerd"]
                direction LR
                shim["kybernate shim<br/>RuntimeClass kybernate"]
                runc["runc"]
            end

            tools["Host: NVIDIA driver · CRIU · cuda-checkpoint"]

            subgraph gpus["GPUs"]
                direction LR
                pool["Kybernate pool<br/>model pods · hot"]
                regular["Regular pool<br/>other GPU pods"]
            end

            subgraph tiers["Node memory and storage"]
                direction LR
                ram["RAM · warm"]
                disk["Disk · cold"]
            end
        end

        registry["Checkpoint registry<br/>planned"]
    end

    clients -->|requests| proxy
    admin --> api
    dashboard --> api
    operator <-->|watch · reconcile| api
    agent <-->|inventory · leases| api
    proxy -->|suspend · resume| agent
    proxy -->|inference| pool
    agent --> shim
    shim --> runc
    shim -.-> tools
    agent -.-> tools
    deviceplugin --> regular
    agent --> pool
    pool <-->|suspend · resume| ram
    ram <-->|spill · restore| disk
    disk <-.->|generations| registry

    classDef hot fill:#d64f2d,stroke:#a93a1e,color:#ffffff
    classDef warm fill:#f0913f,stroke:#d2732a,color:#1d2347
    classDef cold fill:#6f7bb8,stroke:#4b5690,color:#ffffff
    classDef kyb fill:#2e365f,stroke:#2e365f,color:#ffffff
    classDef planned stroke-dasharray: 5 5
    class pool hot
    class ram warm
    class disk cold
    class operator,proxy,agent,shim,deviceplugin kyb
    class dashboard,registry planned
```

The red, orange and blue boxes show where a model's state lives: hot in VRAM, warm in RAM, cold on disk. Dashed boxes are optional or planned.


| Component | Role |
| --- | --- |
| **Queueing proxy** | OpenAI-compatible endpoint in front of the models. It reads the model name, keeps a bounded queue per model and triggers a single restore per model, even when many requests wait for the same one. It drains in-flight requests and SSE streams before a model is suspended, and spreads load across replicas. |
| **Operator and CRDs** | Declarative configuration: GPU pools, models, checkpoint policies. Decides where models run, when they sleep, when replicas are added and which replica makes room for another model. |
| **Node agent** | Runs on every GPU node. It keeps the GPU inventory (model, chip, architecture, VRAM, interconnect) and the reservation of GPUs for Kybernate, configurable through a custom resource. It is the only authority that hands out GPUs from the Kybernate pool, as an exclusive lease over the full GPU set of a model instance (all tensor-parallel ranks at once). It also manages RAM and disk budgets. |
| **Device plugin** | Keeps the Kybernate GPU pool away from the regular scheduler. Normal pods only see the GPUs outside the pool. |
| **Runtime shim** | A containerd shim behind the RuntimeClass `kybernate`. It freezes and restores the complete process tree of a model container with `cuda-checkpoint` and CRIU, including GPU UUID remapping on restore. |
| **Dashboard** *(optional, separate repository)* | GPU inventory with VRAM and topology (NVLink, NVSwitch, PCIe P2P), pool reservation, and the placement and temperature of every model instance. |

A typical model switch:

```mermaid
flowchart LR
    request(["Request for model B"]) --> queue["Proxy queues it<br/>further requests for B wait<br/>for the same restore"]
    queue --> free{"Free GPU set<br/>in the Kybernate pool?"}
    free -->|yes| lease["Node agent leases<br/>the GPU set"]
    free -->|no| room["A replica of model A<br/>drains and goes warm<br/>VRAM → RAM"]
    room --> lease
    lease --> resume["Model B resumes<br/>warm: RAM → VRAM<br/>cold: disk → RAM → VRAM"]
    resume --> release(["Proxy releases the queue<br/>to model B"])

    classDef hot fill:#d64f2d,stroke:#a93a1e,color:#ffffff
    classDef warm fill:#f0913f,stroke:#d2732a,color:#1d2347
    class resume hot
    class room warm
```

Because a frozen model generation can be resumed more than once, Kybernate can also:

- **scale out** a busy model onto every free, compatible GPU set of every node,
- **make room** when another model is requested,
- **rebalance** models between nodes as the load shifts.

## Documentation

- [Website: kybernate.io](https://kybernate.io): what Kybernate does, with an interactive dashboard demo
- [Installation overview](docs/install/README.md): supported combinations of Linux and Kubernetes distributions
- Ubuntu LTS:
  - [Host prerequisites](docs/install/ubuntu/host-basis.md): NVIDIA driver, NVIDIA Container Toolkit, CRIU, `cuda-checkpoint`
  - [K3s, single node](docs/install/ubuntu/k3s/single-node.md)
  - [K3s, multi node](docs/install/ubuntu/k3s/multi-node.md): embedded etcd, every node is control plane and worker
  - [RKE2, single node](docs/install/ubuntu/rke2/single-node.md)
  - [RKE2, multi node](docs/install/ubuntu/rke2/multi-node.md): embedded etcd, servers and agents, Pod Security with the CIS profile
  - [Kubernetes with kubeadm, single node](docs/install/ubuntu/kubeadm/single-node.md): containerd from the Ubuntu archive or Docker's, Calico
  - [Kubernetes with kubeadm, multi node](docs/install/ubuntu/kubeadm/multi-node.md): stacked etcd, control plane nodes and workers
- [Installing Kybernate](docs/install/kybernate.md): Helm chart from `oci://ghcr.io/kybernate/charts/kybernate`, GPU inventory, reservations, leases, the warm and the disk tier, images and standbys, models and the gateway

Every component is installed in its latest release from its upstream source. Nothing is pinned.

For contributors: [Development](docs/development.md) covers the repository layout, build targets, CI and releases.

## Known limits

- Kybernate checkpoints quiescent inference servers. The gateway drains a replica before it ends it for another model and waits for an idle server before it writes an image; a suspend set through a `GPUWorkload` does not wait for running requests.
- A checkpoint resumes only on GPUs of the same chip with enough VRAM, on a CPU with the same features, and on a node with a matching runtime profile: kernel, NVIDIA driver, CRIU and runc. That is why every node builds its own images of a model.
- Tensor parallelism across nodes (NCCL over InfiniBand/RoCE) cannot be checkpointed, because CRIU does not support RDMA resources. Replicas on different nodes are not affected.
- Containers must not use active `io_uring` mappings, CRIU cannot dump them.
- Images live on the disk of the node that wrote them and are not copied between nodes.

## Roadmap

See [ROADMAP.md](ROADMAP.md).

## Authors

<a href="https://cloudcourse.de">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/cloudcourse-logo-dark.svg">
    <img src="docs/assets/cloudcourse-logo.svg" alt="CloudCourse GmbH" height="64">
  </picture>
</a>

Kybernate is developed by **Andre Lohmann** ([lohmann.andre@gmail.com](mailto:lohmann.andre@gmail.com)) and **[CloudCourse GmbH](https://cloudcourse.de)**.

## License

Kybernate is open source under the [Apache License 2.0](LICENSE).
Copyright 2026 Andre Lohmann and CloudCourse GmbH, see [NOTICE](NOTICE).
