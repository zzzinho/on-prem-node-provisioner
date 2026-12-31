# ONP — On-Prem Node Provisioner

[한국어](DESIGN.md)

> In one sentence: a Kubernetes controller that reads what pending Pods require, wakes a suitable on-prem physical node with Wake-on-LAN, and powers the node off after a safe drain once it is empty. Power control is pluggable.

Status: Draft
Audience: open source users and contributors
Scope: Phase 1 (MVP)

---

## 1. Context and Scope

### Background: Node Scaling On-Prem

Matching the number of nodes in a Kubernetes cluster to its workload is a well-solved problem in the cloud. AWS, GCP, and Azure have [Cluster Autoscaler (CA)](https://github.com/kubernetes/autoscaler) and [Karpenter](https://karpenter.sh/). Both tools are built on the same premise: "create a new VM when you need one, and delete it when you don't."

On-prem, that premise breaks. A physical node is **not a resource you create and delete, but one you turn on and off**. The amount of hardware is fixed, and the cost is proportional to the time it stays on (electricity, cooling, noise, and in a homelab, complaints from your family). So node scaling on-prem comes down to two questions:

1. When a workload arrives, **which node should be woken?**
2. When a node is empty, **when and how can it be powered off safely?**

"Creating" a node, meaning OS installation, image baking, and cluster join, is not ONP's concern. ONP assumes that the cluster operator has already done that once. (In this document, "operator" means the person who runs the cluster, not a Kubernetes operator.)

### Existing Solutions

- **Cluster Autoscaler (CA)**: works on top of cloud nodeGroups (such as ASG and MIG). Few adapters exist for on-prem, and the ones that do exist force a "pool of VMs" abstraction. It does not fit a model in which physical nodes are turned on and off.
- **Karpenter**: a workload-aware autoscaler. It looks at what pending Pods actually require (resources, nodeSelector, tolerations, affinity), then picks and provisions a suitable instance type. Its implementation, however, is tightly coupled to cloud provider APIs.

### Where ONP Fits

Both tools assume the cloud's ephemeral node model ("create and delete"). ONP brings the patterns that those tools have proven, workload-aware decisions and declarative CRDs, to on-prem physical nodes. It also makes **power control**, a requirement specific to on-prem, a first-class interface.

|                | Workload-aware       | Declarative model (CRD) | Power plugin      | Target environment |
| -------------- | -------------------- | ----------------------- | ----------------- | ------------------ |
| CA             | Yes (per nodeGroup)  | -                       | -                 | Cloud              |
| Karpenter      | Yes (per Pod)        | Yes                     | -                 | Cloud              |
| **ONP**        | Yes (per Pod)        | Yes                     | Yes (first-class) | On-prem            |

There are three key differences:

1. **Workload-aware, proactive**: ONP reads the spec of a pending Pod directly and wakes "a node that fits this Pod". It does not wait for node utilization to cross a threshold.
2. **Declarative CRD model**: `NodePool` expresses policy, and `Machine` expresses an individual physical node. You manage them as Kubernetes objects, not as a static config file.
3. **Power Provider plugins are first-class**: power control sits behind an interface. Phase 1 implements only WoL, but we separate power control at the design stage so that other backends (IPMI, Redfish, scripts) can plug in with the same shape.

### How It Works (Summary)

```mermaid
flowchart TD
    Pod[Pending Pod] -->|watches| Ctrl["ONP Controller<br/>(control plane)"]
    Ctrl -->|"select Machine,<br/>PowerOn"| PP["Power Provider<br/>(WoL / IPMI / ...)"]
    PP -->|"magic packet /<br/>IPMI cmd"| Node["Physical Node<br/>(already joined)<br/>wakes up → kubelet Ready"]
```

Scale-down runs in the opposite direction. When a node is empty, the controller cordons it, drains it, and marks it `state=ShuttingDown`. The shutdown-agent that runs on that node then executes `systemctl poweroff`.

### Scope of This Document

This document covers the design decisions of **Phase 1 (MVP)**. Phase 1 has these boundaries:

- Runs in a **single cluster** with a single control plane
- Implements **one power provider, WoL** (the interface is general)
- **The operator registers each Machine** (no automatic import)
- **Simple fit-based node selection** (no batch bin-packing)
- **Only the `WhenEmpty` consolidation policy** (no `WhenUnderutilized`)
- **More than one NodePool is allowed** (a label selector groups Machines)

Phase 1 leaves some things out on purpose, such as IPMI/Redfish provider implementations, consolidation, OS/kubelet provisioning, and multi-cluster. The Non-Goals in Section 2 and the Future Work at the end of Section 3 spell these out.

## 2. Goals and Non-Goals

### Goals

- **Workload-aware proactive wake-up**: ONP reads the spec of a pending Pod directly (resource requests, `nodeSelector`, `tolerations`, required `nodeAffinity`), picks a physical node that can take the Pod, and wakes it. It does not wait for a utilization metric to cross a threshold.
- **Safe scale-down**: when a node is empty and stays empty for `consolidateAfter`, ONP cordons it, drains it, and powers it off, in that order. ONP respects PDBs (`PodDisruptionBudget`) and stops when a drain is blocked.
- **Declarative CRD model**: `NodePool` holds the policy of a node pool, and `Machine` holds the identity and power metadata of an individual physical node. You manage them as Kubernetes objects, not as a static config file.
- **Pluggable Power Provider**: power control sits behind the `PowerProvider` interface. Phase 1 ships only the WoL implementation, but other backends (IPMI, Redfish, scripts) can plug in with the same shape.
- **Operational safeguards**: a `minNodes` floor and a `maxConcurrent` cap on simultaneous drains per NodePool, an `onp.zzzinho.github.io/do-not-disrupt` opt-out per Node or Pod, `cooldown.scaleDown`, and a configurable drain `timeoutSeconds`. Every default is on the "conservative and safe side".
- **Standard observability**: the `/metrics` endpoint exposes Prometheus-compatible metrics (scale decisions, node state transitions, drain results, and so on).

### Non-Goals

- **OS/kubelet installation, node image management, and PXE/cloud-init.**
  **Reason**: this is one-time work that the operator does once. ONP works on the assumption that it "only handles the power of nodes that have already joined the cluster".
- **Joining new nodes to the cluster.**
  **Reason**: the first join is tied up with bootstrap, secrets, and network policy, and goes beyond what one tool can take responsibility for. ONP is responsible only for starting existing nodes again.
- **Node health checks, self-healing, and hardware diagnostics.**
  **Reason**: this belongs to existing tools such as [Node Problem Detector](https://github.com/kubernetes/node-problem-detector). ONP trusts only the `Ready` signal in `Node.Status.Conditions`.
- **Pod scheduling itself.**
  **Reason**: kube-scheduler does this. ONP only simulates the question "if I wake this node, will this pending Pod be scheduled?" with an internal fit checker. It takes no part in the actual binding.
- **Consolidation / bin-packing (Phase 1).**
  **Reason**: Phase 1 supports only the `WhenEmpty` policy. `WhenUnderutilized` moves workloads because a node is "not full enough". Proving that this is safe is a large burden, so we defer it to Phase 2 or later.
- **Actual IPMI/Redfish provider implementations (Phase 1).**
  **Reason**: Phase 1 only defines and validates the interface. Carrying two or more backends in Phase 1 would build up debt before we have validated what the abstraction costs.
- **Multi-cluster and multi-tenancy.**
  **Reason**: ONP assumes one cluster and one controller. Sharing a node pool across clusters takes the permission model, leader election, and power locking to another level of complexity.
- **`--force` drain as the default behavior.**
  **Reason**: by default ONP respects PDBs and graceful termination, and stops when it is blocked. Force is allowed only as an explicit opt-in per NodePool, and even force respects PDBs. There is no option that bypasses the Eviction API. We do not create defaults that "silently lose data".

## 3. Design

### 3.1 Overview

ONP is split into **three components**. A single binary was an option, but two physical constraints of an on-prem environment lead naturally to three. (a) A WoL magic packet is an L2 broadcast, which a controller Pod cannot easily send itself. (b) To power a node off, something has to run a command on that node.

#### Components

- **`onp-controller`**: a Deployment with one replica and leader election by default. It runs on always-on nodes (`onp.zzzinho.github.io/always-on=true` nodeSelector). All reconciliation logic lives here: watching `NodePool` / `Machine`, watching pending Pods, fit simulation (which Machine, if woken, would let this Pod schedule), drain orchestration, and state machine transitions. It does not perform side effects on the outside world (power on/off) itself. It delegates them to the two agents.

- **`onp-wol-agent`**: a DaemonSet with `hostNetwork: true`. It runs **only on always-on nodes (the control plane or equivalent nodes)**, restricted by a nodeSelector. The controller sends it an HTTP/JSON request, "send a magic packet to this MAC address", and the agent sends the packet as an L2 broadcast from the host network interface. It holds no state. It only turns the request it receives into a packet. (This is a single one-shot request, so standard library HTTP is enough and gRPC is not needed. That avoids the protoc toolchain and extra dependencies. The transport is hidden inside the `PowerProvider` implementation and can be replaced later.)

- **`onp-shutdown-agent`**: a DaemonSet with `privileged: true` that enters the host PID/network namespaces. It runs **only on managed nodes (the nodes that ONP turns on and off)**. It watches the `Machine` object that corresponds to its own host, and executes `systemctl poweroff` once `state == ShuttingDown` and the drain is complete. The controller does not have to carry SSH or IPMI credentials.

#### Why Three Components

Three components add operational complexity (three images, three sets of RBAC, an upgrade order). We split them anyway because each split clearly solves **exactly one problem**.

- **Separate wol-agent**: a WoL magic packet is normally delivered as a broadcast within the same L2 segment. The controller Pod runs inside the CNI overlay, so it cannot easily send a broadcast directly from the host NIC (behavior differs by CNI and plugin, and the broadcast is often blocked). A `hostNetwork` DaemonSet is the simplest solution. Running the controller itself with `hostNetwork` was an option, but then the whole controller would bypass the CNI, and the reconciliation logic would no longer fit the network policy model. **Trade-off**: it is cleaner to take out only the responsibility for sending and make it a small DaemonSet.

- **Separate shutdown-agent**: there are three ways to power a node off: SSH, IPMI, or an agent. SSH requires the controller to store keys, which exposes more secrets. IPMI depends on BMC credentials and network reachability, which homelabs and small environments often lack. **An agent that runs `systemctl poweroff` on its own node** makes the fewest assumptions. Phase 1 covers only this one path, in depth. IPMI/Redfish will plug in later as another implementation of the Power Provider interface (for the power-on path). The power-off path is always the agent.

- **The opposing trade-off**: three components are clearly heavier than one. But every other way around the two constraints above (sending an L2 broadcast, running a power command on the node) gathers more permissions and secrets in the controller, which makes the security exposure worse. Under these constraints, three is the **minimum split**.

#### Component Diagram

```mermaid
flowchart LR
    Pod[Pending Pod]

    subgraph CP["Control plane node (always on)"]
        Ctrl["onp-controller<br/>(Deployment)"]
        WoL["onp-wol-agent<br/>(DaemonSet, hostNetwork)"]
    end

    subgraph MN["Managed node (turned on and off by ONP)"]
        Kubelet[kubelet]
        Shut["onp-shutdown-agent<br/>(DaemonSet, privileged)"]
        OS[("Node OS")]
    end

    API[(Kubernetes API)]

    Pod -.->|watch| Ctrl
    Ctrl -->|"HTTP:<br/>WakeRequest(mac)"| WoL
    WoL ==>|"magic packet<br/>(L2 broadcast)"| MN
    Kubelet -->|Node Ready| API
    API -.->|watch| Ctrl
    Ctrl -->|"update Machine<br/>state=ShuttingDown"| API
    API -.->|"watch own<br/>Machine"| Shut
    Shut ==>|systemctl poweroff| OS
```

Dotted lines are watches, thick arrows are physical side effects (sending a packet, cutting power), and plain arrows are API calls. The controller does not talk to nodes directly. It delegates waking to wol-agent and powering off to shutdown-agent. Neither agent holds state. The authoritative state is always the `Machine` object in the Kubernetes API.

### 3.2 API Sketch

ONP introduces two CRDs: `NodePool` (policy) and `Machine` (the identity and power metadata of an individual physical node). Below is a sketch of **only the fields that bear directly on design decisions**. The full schema (validation rules, defaults, optional/required markers, and so on) is in the CRDs in [`charts/onp/crds`](../charts/onp/crds). On a cluster with ONP installed, `kubectl explain machine.spec` also shows it.

The API group and the prefix of labels and annotations are `onp.zzzinho.github.io`. These names are hard to change after publication, so ONP uses a GitHub Pages domain that the project actually owns, not a domain that someone else registered.

#### `NodePool` (sketch)

```yaml
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: NodePool
spec:
  minNodes: 1                       # scale-down floor (ONP does not wake nodes to reach it)
  maxNodes: 8                       # maximum number of nodes that may be awake (ceiling)

  machineSelector:                  # groups the Machines that belong to this pool by label
    matchLabels:
      onp.zzzinho.github.io/pool: gpu

  template:                         # label/taint hints applied to the Node once it wakes
    labels: { ... }
    taints: [ ... ]

  disruption:
    consolidationPolicy: WhenEmpty  # the only one in Phase 1
    consolidateAfter: 10m           # how long a node must stay empty before power-off
    maxConcurrent: 1                # how many nodes per pool may go down at once (safeguard)

  cooldown:
    scaleUp: 1m                     # cooldown between wake decisions
    scaleDown: 5m

  drain:
    timeoutSeconds: 300
    force: false                    # false by default. Explicit opt-in.

  nodeRetention: Retain             # Retain (default) | Delete: whether to delete the Node object after ONP powers the node off (0.8.0)
```

#### `Machine` (sketch)

```yaml
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: Machine
metadata:
  name: node-a01                    # = Node name (Phase 1)
  labels:
    onp.zzzinho.github.io/pool: gpu
spec:
  nodeName: node-a01                # same as metadata.name in Phase 1. Immutable (CEL)

  capacity:                         # used to compute fit while the node is off (source of truth)
    cpu: "16"
    memory: 64Gi
    nvidia.com/gpu: "1"

  labels: { ... }                   # merged with NodePool.template and applied to the Node

  power:
    provider: wol                   # discriminated union by provider
    wol:
      macAddress: "aa:bb:cc:dd:ee:ff"
      broadcastAddress: "192.168.1.255"

  shutdown:
    provider: agent                 # agent is the only one in Phase 1

status:
  state: Off                        # Off | Booting | Ready | Draining | ShuttingDown | Failed
  lastNode: { ... }                 # snapshot of a Node deleted under nodeRetention: Delete (for fit, 0.8.0)
  conditions:                       # standard condition pattern
    - type: PowerOnSucceeded
      status: "True"
      lastTransitionTime: ...
```

#### Key Trade-offs

**Putting `capacity` in the spec.** The most natural place is `status`, because the actual capacity is a value that the kubelet reports after the node is on. But ONP's key decision (the fit check) happens **while the node is off**. For a node that is off, status is stale or empty. So we put capacity in the spec, and the source of truth is **an accurate value written by the operator**. The cost is clear: if a person writes the wrong value, the controller makes the wrong fit decision. To make up for this, ONP compares the declared value with `Node.Status.Allocatable` while the node is on, and warns with a Warning Event (`CapacityDrift`) when they differ. It does not correct the value, because the difference may be what the operator intended. A warning that fires every time makes people ignore real mismatches too, so ONP compares each resource once, at a time when its value means something (0.8.6). Native resources that the kubelet reports itself (cpu, memory, and so on) are compared when the Machine becomes Ready. Declared extended resources (`nvidia.com/gpu`) are compared on `Ready → Draining`. A device plugin registers after the Node becomes Ready (30 to 90 seconds later in all 4 boots on real hardware), so at the moment of Ready an extended resource is always 0 or missing. By the time a drain starts, the plugin has had the whole time the node was on to register, so a resource that is still missing or different is a real difference. Memory varies by a few Ki from boot to boot even on the same machine with the same kernel (16128660Ki to 16128672Ki), so ONP treats a difference of up to 1Mi as equal. This tolerance is a fixed value, not a ratio, so it does not hide a real change, such as a new kubelet reservation, even on a large node. Every other resource must match exactly.

However, a node that is off still **keeps its Node object** under the default (`nodeRetention: Retain`). So fit uses not only the spec but also the facts that remain on that object (0.7.0). Labels (`kubernetes.io/os`, `arch`, GFD/NFD labels) and any cordon or taint that the operator set are still there after boot, so ONP copies them to the virtual node that it checks the Pod against. It leaves out the `node.kubernetes.io/*` lifecycle taints, `node.cilium.io/agent-not-ready` (which clears after boot), and ONP's own cordon. For capacity, only native resources (cpu, memory, and so on) take the smaller of the spec value and the last reported allocatable. A declared extended resource (`nvidia.com/gpu`) is not capped, because a device plugin can report 0 before it registers or right after it stops. A resource that is not in the spec takes the Node's value, and ONP subtracts the requests of Pods that are still assigned to the node (DaemonSet Pods and so on). The node affinity of the PVs that a Pod mounts is also part of the decision.

In a pool with `nodeRetention: Delete`, a node that is off has no Node object (0.8.0). In that case the `Machine.status.lastNode` snapshot, saved just before the deletion, takes the Node's place and goes through the same rules above. The snapshot holds the labels, the taints other than lifecycle taints, the allocatable, and the DaemonSet requests. There is no separate path, so the same rules hold: template and Machine labels win, and extended resources have no cap. When a real Node exists, the real Node always wins. ONP uses the snapshot only for fit and never writes it back to the Node. If ONP wrote labels that kubelet, NFD, and gpu-operator write again themselves, ownership would become tangled. Labels that an operator added by hand do not come back after re-registration, or another writer may overwrite them with a different value. So operators declare the labels they own in `Machine.spec.labels` or the pool template, and ONP applies them when the Machine becomes Ready.

**Validation lives in the CRD schema, with no admission webhook.** If a wrong value passes `kubectl apply`, it surfaces much later as a failed power-on or a controller error (for example, `5 minutes` breaks decoding of the entire `NodePool` list). So the schema (`Pattern`, `Minimum`, CEL `XValidation`) rejects malformed durations, MAC addresses, and broadcast addresses, negative capacity, `minNodes` > `maxNodes`, an empty `nodeName`, and a `wol` provider without a `wol` block. A webhook does not suit a project of this size. It adds certificates and more things to deploy: a server, a `ValidatingWebhookConfiguration`, and a point of failure that blocks every apply when that server is down. The API server evaluates schema rules itself, so they add no point of failure. The price is that the schema cannot validate anything that requires looking at two objects together. The controller still reports `PoolConflict`, where one Machine falls into two pools, with an Event. When an object that is already stored breaks a new rule, Kubernetes 1.30 and later let an update through if the value is unchanged, and 1.29 and earlier reject it. Tightening validation after v1.0 would be a breaking change, so we added it before then.

**`Machine.name = Node.name`.** Separate names would have an advantage: they would cleanly express a node replacement (different hardware in the same place). In Phase 1, though, the one-to-one mapping of the two names buys far more in simple debugging. `kubectl get machine node-a01` and `kubectl get node node-a01` point to the same node. To replace a node, you delete the Machine object and create it again. We will look at separating the names again in Phase 2 or later.

**`machineSelector` (label) vs `ownerReference`.** An ownerReference is good at expressing a tight coupling between a pool and its machines, but ONP's operating model is "the operator registers Machines first, and a NodePool groups them by label later". An ownerRef depends on the order of registration, and taking a Machine out of a pool for a while or moving it would mean editing the object instead of changing one label line. A label also follows Kubernetes convention (for example, the `Service` → `Pod` label selector). **The opposing trade-off**: one Machine can match two NodePools at the same time. In that case the controller detects the conflict, reports it with a `PoolConflict` Event, and does not pick either pool. The Machine is left out of automatic scale-up and scale-down candidates. A manual drain uses the most conservative policy of the matching pools (no force, the shortest timeout). When the Machine becomes Ready, only its own labels are applied to the Node, without a pool template.

### 3.3 Key Workflows

Scale-up and scale-down are ONP's two key workflows. Both run on a state machine that uses **`Machine.status.state` as the single source of truth**. The controller and shutdown-agent coordinate through CRD watches, not RPC choreography. The wol-agent is stateless and only serves a single HTTP request.

#### Scale-up

```mermaid
sequenceDiagram
    autonumber
    participant Sched as kube-scheduler
    participant Ctrl as onp-controller
    participant API as Kubernetes API
    participant WoL as onp-wol-agent
    participant OS as Node OS
    participant Kub as kubelet

    Sched->>API: Pod Pending / Unschedulable
    API-->>Ctrl: watch event
    Ctrl->>Ctrl: fit-check (pick candidates from the off Machines)
    Ctrl->>Ctrl: check maxNodes / cooldown
    Ctrl->>API: re-read the candidate's pool and members, then judge maxNodes / cooldown again (bypassing the cache)
    Ctrl->>WoL: HTTP WakeRequest(mac, broadcastAddr)
    WoL->>OS: magic packet (L2 broadcast)
    WoL-->>Ctrl: request accepted
    Ctrl->>API: Machine.status.state = Booting
    OS->>Kub: boot → kubelet start
    Kub->>API: Node register / Ready
    API-->>Ctrl: Node Ready event
    Ctrl->>API: Machine.status.state = Ready
    Sched->>API: bind Pod → Node
```

If the controller does not see Node Ready within the boot timeout (controller flag `--boot-timeout`, 10 minutes by default), it sets `Machine.status.state = Failed` and emits an Event. This is a controller-wide setting, not a per-pool one, because the boot SLA depends on hardware, BIOS, and network characteristics rather than on workload policy (`NodePool`). Setting it once per deployment is the natural choice. While a Machine is Booting, once the polling interval (15 seconds) has passed since `BootStartTime`, every Booting reconcile sends `PowerOn` again. ONP resends because a Machine enters `Off` (Node NotReady) when the kubelet stops, which is before the OS has finished shutting down, and a first magic packet sent right after that can be dropped. (Power-on is a no-op on a board that is already on, so repeating it is safe.) The decision to resend does not look at when the last command was sent. Reconciles run not only on the 15-second requeue but also on Machine and Node events (neither watch has a predicate), so at the moment the kubelet registers the Node, two or three commands go out tens of milliseconds apart. In three wakes on real hardware on 2026-12-13, the intervals were 15.0 s, 13.6 s, 14.0 s, 2.8 s, and 27 to 50 ms, and each wake sent 4 or 5 commands. This does no harm with WoL. State transitions, Events, the retry timeout, and the boot timeout stay the same, and only `onp_power_on_total` rises by the number of commands sent. A BMC-based provider is different. Each call takes seconds, and the Machine controller has one worker, so reconciles of other Machines are delayed. Some BMCs may also answer with an error when they are told to power on a system that is already on (this is a guess that we have not checked). So before we add a BMC provider, we will limit resends based on the last send time (ROADMAP Phase 2). Resends continue until just before `Failed`, so a host that took the last packet late or that has a long POST can come up after `Failed`. For that reason the Machine holds a `maxNodes` slot for one boot timeout after the moment it becomes `Failed` (0.8.4). The rules and limits are the same as for the power-on errors below. "Ways Out of `Failed`" below describes the rules after that.

If the power-on request itself returns an error, the Machine does not go to Booting, and ONP tries again every 15 seconds from `Off`. Such errors are wol-agent being down, a token mismatch, the agent failing to send, a Machine without `power.wol`, and, from 0.8.4, a provider that is not registered in the controller or whose `CanPowerOn` is false. This wake keeps holding its `maxNodes` slot. The node will come on once the agent recovers, so releasing the slot and waking another Machine could exceed the cap. Instead, if the power-on still fails after `--power-on-retry-timeout` (30 minutes by default) has passed since the first failure of this wake, ONP moves the Machine to `Failed` (reason `PowerOnTimeout`) and removes wake-now (0.8.3). It does not release the slot right away, though. The packet may have gone out even if the response was an error (the agent sent it, and then the request timed out), or a person may have turned the host on. If ONP released the slot at this point and woke another Machine, a node that came up late would push the pool over the cap. So for one boot timeout after the moment the Machine becomes `Failed` (the `lastTransitionTime` of the Ready condition), it counts toward the cap even if its Node is NotReady, and a blocked Pod is judged again when that window ends. After the window, the existing rule applies, and the Machine counts only while its Node is Ready. So it can take up to the retry timeout plus one boot timeout (40 minutes by default) until another Machine is woken in place of one that keeps failing to power on. A Machine that became `Failed` on the boot timeout holds its slot for the same window (0.8.4). So it takes two boot timeouts (20 minutes by default) from Booting until another Machine is woken. If power-on fails until just before the retry timeout, is then accepted, and the Node does not become Ready, it takes up to the retry timeout plus two boot timeouts (50 minutes by default). ONP cannot prevent a node from coming up after the window. That node is adopted as `Ready`, and together with the Machine woken in the meantime it exceeds the cap by one. ONP does not power a node off just because the cap is exceeded, so the pool stays over the cap until one of the two becomes empty and is scaled down. We did not make the window unlimited because one Machine that is truly dead would then block the pool's scale-up forever. So we accept two risks: a node that comes up more than one boot timeout after the last power-on, and a node that a person turns on after the window. The retry timeout is counted from the `lastTransitionTime` of `PowerOnSucceeded=False` (reason `PowerOnFailed`). We used a condition to avoid a new status field. In return, ONP closes this failure record on success (True), when the retry timeout runs out (reason `PowerOnTimeout`), when wake-now is withdrawn, on Node Ready, and on entry to `Off` (NodeLost, power-off), so that a failure from an earlier wake does not count toward the next wake's retry timeout. The retry timeout is longer than the boot timeout because ONP does not wake a `Failed` Machine again on its own, and a short outage, such as an agent rollout or restart, should not become work for a person.

**Futile wakes.** Fit does not check every condition that kube-scheduler checks (an unbound immediate PVC, topology spread, inter-Pod affinity), so a Pod may not land on the node that was woken for it. Left alone, the empty node is powered off and the same Pod wakes it again, without end. ONP does not imitate those conditions one by one. It looks at the result. A wake is futile if the node that the Pod waited for was open to the Pod for 2 minutes (readySettle) and the Pod is still pending. Open means that the node is Ready, the Pod fits it according to fit, and it has no other workload. For 1 hour from then on ONP does not wake that Machine for that Pod, and each further futile wake doubles the time, up to 24 hours. The other Machines stay candidates. The conditions that fit does not check can differ from node to node, so if ONP stopped every wake for the Pod, a Pod that can land on another node would never get that node. When its time is over, the Machine is a candidate again, but ONP picks it after the candidates that never had a futile wake. Otherwise, when `maxNodes` or a cooldown blocks the other candidates for longer than that time, best-fit would pick the futile Machine again and again. If another Pod causes a Machine that ONP holds back to be powered on, this Pod does not wait for it and does not count it again. When there is no candidate to wake, no wake in flight, and no candidate that waits for a cooldown or `maxNodes`, a `ScaleUpFutile` Event names the futile Machines and the times, together with the reasons why the other Machines cannot be woken. ONP still looks again every 60 seconds, so a Machine that was just added or just powered off soon becomes a candidate. The number of futile wakes for a Pod that can land nowhere is proportional to the number of Machines. If no other workload uses the node, or if `consolidateAfter` is 2 minutes or longer, it is at most five for each Machine in the first 24 hours. Pods that waited for the same wake (the replicas of one Deployment) each get the same verdict, so the wakes do not repeat once per Pod. When ONP sees another workload on the node, it starts the 2 minutes over. That workload may have kept the Pod off the node (an anti-affinity replica), and the Pod may land there when it ends. For a node whose drain stopped and returned it to `Ready`, the 2 minutes also start over at that time, because the cordon kept the Pod off the node during the drain. With a short `consolidateAfter`, the node is powered off before the controller looks at the Pod again. In that case ONP measures up to the time the drain started. If that is less than 2 minutes, it is added to the next wake. Otherwise a node on which a short Pod runs first after every wake would never reach the 2 minutes, and would be woken again and again. The time of a node that failed to boot or was lost does not count. The record is kept per Pod and Machine in the controller's memory, and is deleted when the Pod is bound or gone, or when no pool has the Machine any more. It is not in a CRD because losing it costs only one more wake per Pod and Machine after a restart. There are three accepted limits. First, a node that takes longer than the settle time to be usable (a slow device plugin, slow volume provisioning) is also judged futile, and ONP wakes the next Machine. If the Pod lands while the node is still on, the record is deleted. Second, the record is per Pod, so if Pods that cannot land appear at different times, each of them causes its own wakes (CronJobs included). Third, if another workload uses the node after every wake and the node is powered off as soon as that workload ends (`consolidateAfter` close to 0), the open time adds up only a little at a time, so it takes several wakes before ONP judges them futile. If a PVC that the Pod uses does not exist at all, ONP knows that before the wake, so it treats every node as unfit.

**Cordon lifecycle (scale-down ↔ scale-up).** A node that scale-down cordoned stays cordoned through `Draining → ShuttingDown → Off` and is powered off in that state. When scale-up later wakes it and it becomes `Ready`, the controller uncordons it automatically. Phase 1 nodes are long-lived, so the same Node object is reused. If ONP did not lift the cordon, the woken node would stay `unschedulable` and could not take the very pending Pod that it was woken for. To avoid lifting a cordon that an operator set by hand, ONP puts an `onp.zzzinho.github.io/cordoned-by-onp` marker on the Node when it cordons the Node itself, and on wake it uncordons **only nodes that carry the marker** (the uncordon on the drain timeout path removes the same marker). A cloud autoscaler throws the whole node away and creates a new one. This lifecycle is specific to the on-prem model of "turn the same node off and on again". In a pool with `nodeRetention: Delete`, the Node object is deleted at power-off, so a woken node is a Node that the kubelet has newly registered. It has no cordon to lift and no marker.

#### Scale-down

```mermaid
sequenceDiagram
    autonumber
    participant Ctrl as onp-controller
    participant API as Kubernetes API
    participant Shut as onp-shutdown-agent
    participant OS as Node OS

    Ctrl->>Ctrl: confirm that the Node is Ready and 2 minutes (readySettle) have passed since Ready
    Ctrl->>Ctrl: detect an empty Node (excluding DaemonSet/static Pods)
    Ctrl->>Ctrl: confirm that consolidateAfter has elapsed
    Ctrl->>API: re-read the pool, its members, and the Node (bypassing the cache)
    Ctrl->>Ctrl: check minNodes (only members whose Node is Ready) / maxConcurrent / do-not-disrupt
    Ctrl->>API: Machine.status.state = Draining
    Ctrl->>API: cordon Node
    Ctrl->>Ctrl: wait one poll (10 s) from the start of the drain (so that the scheduler sees the cordon, even on a node cordoned in advance)
    opt drain requested by an operator (drain-now=true)
        Ctrl->>API: Eviction API (respecting PDBs)
    end

    alt drain complete
        Ctrl->>API: check the node's Pods again (bypassing the cache)
        Ctrl->>API: Machine.status.state = ShuttingDown
        API-->>Shut: watch event
        Shut->>OS: systemctl poweroff (once per ShuttingDown episode)
        OS-->>API: Node NotReady
        API-->>Ctrl: Node NotReady event
        Ctrl->>API: Machine.status.state = Off (only if the NotReady transition came after the request)
        opt nodeRetention: Delete (no operator signal)
            Ctrl->>API: Machine.status.lastNode = Node snapshot
            Ctrl->>API: delete Node (UID and resourceVersion preconditions)
            API-->>API: PodGC cleans up the remaining DaemonSet Pods
        end
    else automatic scale-down, and a Pod is on the node
        Ctrl->>API: uncordon Node (only a cordon that ONP set)
        Ctrl->>API: Machine.status.state = Ready + ScaleDownAborted Event
    else drain timeout (force=false, the default)
        Ctrl->>API: uncordon Node (only a cordon that ONP set)
        Ctrl->>API: Machine.status.state = Ready + Event
    end
```

#### Key Trade-offs

**The CRD as the source of truth for the state machine.** The alternative was direct RPC between the controller and shutdown-agent (for example, the controller calling the agent to say "power off now"). RPC choreography has the advantage that one flow is easy to follow in one place in the code, but when the controller restarts, the state of in-flight calls is lost. With a CRD, the controller can die and come back at any time, look only at `Machine.status`, and continue to reconcile from the same place (idempotent). Another large benefit is that one watch is all the communication with shutdown-agent needs, with no separate channel. **Cost**: the latency of one more CRD update, and slightly less direct tracing of cause and effect, because a state transition happens across two reconciles instead of in one line of code.

**Default behavior when a drain fails.** There were three options: (a) push through with force, (b) stop, (c) make it configurable. We chose (c), with (b) as the default. This is a direct application of the principle in this design doc's Non-Goals: "we do not create defaults that silently lose data". Force turns on only with an explicit opt-in per NodePool, `drain.force: true`. A drain that stops returns the Machine to `Ready`. Nothing was powered off and the node keeps running its Pods, so nothing is ambiguous. (Up to 0.8.6, ONP moved the Machine to `Failed` and a person had to clear it.) The cost of this decision is that the node stays on. The operator looks at the `DrainTimeout` Event and the metrics, and clears the Pods that block the drain. While a blocking Pod remains, the node is not empty, so automatic scale-down does not repeat the same drain. However, if ONP cannot cordon an empty node (for example, an admission webhook refuses the cordon), automatic scale-down stops with `ScaleDownAborted` after 10 seconds and repeats at the interval of `consolidateAfter` and `cooldown.scaleDown`.

**Automatic scale-down does not evict.** `WhenEmpty` promises that ONP powers off only empty nodes. A Pod can arrive after ONP chooses an empty node and before the cordon reaches the scheduler. Up to 0.9.0, ONP could not tell this drain from a manual one, so it evicted that Pod and powered the node off. Now a drain that ONP started on its own removes the cordon and returns to `Ready` when it sees a workload Pod. It also clears the empty-node timer, so the node must be empty for `consolidateAfter` again. ONP does not count this as a drain timeout or in the failure metric. Two places record who asked for the drain. In `Ready`, it is the value of `onp.zzzinho.github.io/drain-now` (`true` from an operator, `when-empty` from ONP). In `Draining`, it is the reason of the `DrainSucceeded` condition with status `Unknown` (`RequestedByOperator`, `RequestedByScaleDown`). The reason is part of the same write as the transition to `Draining`, so it survives a controller restart between any two writes. ONP evicts only on `RequestedByOperator`, and does not evict when there is no record, as with a Machine whose status was edited by hand. If an operator sets `drain-now=true` during an automatic drain, ONP changes the reason and continues it as the operator's drain. **Alternatives**: a new status field needs a CRD update, and Helm does not update CRDs. If the operator misses that step, the API server silently drops the field, and a manual drain cannot evict. Keeping the annotation until the drain ends could not tell a `true` that 0.9.0 failed to remove from an operator's `true`. At the time of this decision, the API group was the same as in 0.9.0. **Cost**: the controller makes a decision from the reason of a condition that it wrote itself. It already does this with the reason of the `Ready` condition (`PoweredOff`, and the cause of `Failed`).

**The Node object of a node that is off: keep it or delete it (0.8.0).** Phase 1 kept the Node as NotReady, because operator cordons, labels, and taints sit on that same object and fit can read them. The price is that a node that is off and its DaemonSet Pods stay frozen in `kubectl` as `NotReady` and `Running`. For pools that want nodes to "disappear when they are off", as in an EKS node group, we added `nodeRetention: Delete` to NodePool as an additive enum and made `Retain` the default. Deleting a Node also removes the operator signals on it, so deletion is an opt-in rather than a default that silently loses them. ONP deletes a Node only **when ONP itself powered it off** (Ready reason `PoweredOff`). A node that went Off through external loss (`NodeLost`) may still be on and only disconnected. If ONP deleted that Node, PodGC would force-delete Pods that are still running, the same Pods would start on another node (split-brain), and the running kubelet would not create the deleted Node again. For the same reason, ONP does not delete the Node of a `Failed` Machine, or the Node of a Machine that went from there to Off as `NodeLost`. Even after ONP powers a node off, a person may have turned the host on again. The controller records the time it confirmed Off in `status.powerOffTime`, and it does not delete a Node that was created (re-registered) after that time or that has a kubelet heartbeat after it. If ONP deleted a Node that had just registered and was not Ready yet, the running kubelet would not register it again. This Node soon becomes Ready and is adopted, so ONP does not warn about it. The reference time is a separate field, not the `lastTransitionTime` of a condition, because that value moves only when the status of the condition changes. ONP confirms Off after it sees Node NotReady, so the confirmation comes later than the kubelet's last status update (measured: the node controller changed the status to Unknown about 40 seconds after the last heartbeat). The heartbeat uses the kubelet's clock and the reference time uses the controller's clock. A fast kubelet clock errs on the side of not deleting. A slow one errs the other way: the new heartbeat of a host that was powered on again carries a time before the reference, so ONP can delete that Node during the few seconds before it becomes Ready. This needs a clock that is behind by more than the time the host was off, so we accept the risk. ONP does not delete a Node that carries an operator signal (a cordon without the ONP marker, `do-not-disrupt`, `always-on`), and it reports this with a `NodeRetained` Event. The deletion is the first step of `reconcileOff` and comes before power-on (after power-on, ONP could delete a Node that a new kubelet is using). It carries UID and resourceVersion preconditions so that only the observed object is deleted. ONP deletes the Node only after it has saved the snapshot to status. If the deletion itself fails, ONP reports `NodeDeleteFailed`, keeps the Node (= Retain), and does not block the wake. A resourceVersion conflict (Conflict) does not count as a failure, however. The node controller updates the Node to NotReady at the same moment that ONP confirms Off, so on a real cluster the deletion conflicts once almost every time (measured on 0.8.0). ONP judges and deletes again 1 second later, without a warning (0.8.1). The wake in that same reconcile still goes ahead. Measured (2026-12-05, microk8s): PodGC cleaned up the Pods about 40 seconds after the Node was deleted, calico reclaimed the IP block after about 4 minutes, the kubelet registered again with a new UID at boot (the wake still took 33 seconds), and the NFD and GPU labels were restored 33 to 64 seconds after Ready. **Cost**: operators must copy the labels they own to the Machine or the template. The snapshot holds the facts as of the last power-off, so hardware that changed after that is not reflected in fit until the next boot.

**Deciding success after sending WoL.** A WoL magic packet has no ack. ONP cannot tell whether the packet reached the NIC, whether it arrived and the BIOS ignored it, or whether the boot stopped halfway. So ONP defines success as the **Node Ready signal**, not as a successful send. If Ready does not arrive within `bootTimeout`, the Machine is Failed. If Ready arrives even after that, ONP follows the signal and moves the Machine to `Ready`. The same model will hold when IPMI/Redfish providers arrive. Even if a power command has an ack, in the end only Node Ready guarantees that the node has actually joined.

#### Ways Out of `Failed`

`Failed` mostly means that ONP cannot know the state of the host. Either ONP woke the host and no Node came up, or ONP powered the host off and did not see it go down. The one other case is a Node that came up but refused the template. Up to 0.8.6 `Failed` was a final state, and the operator had to edit `Machine.status` by hand. Now the reason of the `Ready=False` condition and the Node give the answer. There is no new status field or annotation.

```mermaid
stateDiagram-v2
  state "Failed: BootTimeout, PowerOnTimeout" as Wake
  state "Failed: TemplateRejected" as Tmpl
  state "Failed: ShutdownTimeout" as Shut
  Wake --> Ready: Node Ready, template applied
  Tmpl --> Ready: template applied (retried every minute)
  Tmpl --> Off: Node NotReady (NodeLost, 1-minute grace)
  Shut --> Off: Node NotReady after the failure (NodeLost, 1-minute grace)
  Wake --> Off: wake-now from the operator
  Tmpl --> Off: wake-now from the operator
  Shut --> Off: wake-now from the operator
```

- **`wake-now` clears every `Failed`.** ONP moves the Machine to `Off` and leaves the annotation in place, so the existing `Off` path adopts a Node that is up or powers the host on. When a Machine enters `Failed`, ONP writes the status first and then removes any remaining `wake-now`. In the reverse order, the Machine would for a moment be `Off` without `wake-now`, lose its `maxNodes` slot, and let another Machine be woken. The price is that if the removal fails, ONP reads the leftover annotation as an operator request and wakes the Machine once more (it adopts a node that is on and lifts ONP's cordon). The Machine keeps its slot throughout. ONP reports `drain-now` with `DrainRefused` and removes it.
- **`ShutdownTimeout` trusts only a NotReady transition that came after the failure.** A node that was already NotReady before that may be on and disconnected. A node that goes down after the failure is also recorded as `NodeLost`, so ONP does not delete its Node object in a `nodeRetention: Delete` pool.
- **A Machine whose wake failed stays `Failed` until its Node becomes Ready or an operator sets `wake-now`.** Only Machines that are `Off` are candidates for scale-up. A `Failed` Machine with `wake-now` is treated as waking and counts toward `maxNodes`.
- **A write that leaves `Failed` loses if the cache is stale.** ONP uses a plain `Status().Update` and does not cover up a Conflict with a retry. If the cache was behind, ONP looks at the new state and decides again.

Rejected alternatives:

- **Move `Failed` → `Off` after a set time.** Time is not evidence that the host is off. In simulation, this deleted the Node object of a running node and exceeded `maxNodes`.
- **A new annotation for recovery.** Its meaning overlaps with `wake-now`. Both say "I want to use this node again", and the `Off` path already adopts a node that is on.
- **Scale-up automatically wakes a failed Machine again.** This gets entangled with candidate order, limits on concurrent retries, and `cooldown.scaleUp`, and a retry would start the cooldown and delay waking a healthy Machine. We will look at this again if there is evidence that failures are frequent.

### 3.4 Pluggability

Power control sits behind the `PowerProvider` interface. Phase 1 ships only the WoL implementation, but the shape of the interface leaves room for IPMI, Redfish, and scripts from the start.

#### Interface (Conceptual)

```
PowerProvider:
    Name() string
    PowerOn(ctx, Machine) error
    PowerOff(ctx, Machine) error
    PowerStatus(ctx, Machine) (State, error)
    Capabilities() { CanPowerOn, CanPowerOff, CanQueryStatus }
```

Callers do not call methods unconditionally. They branch behind a guard such as `provider.Capabilities().CanPowerOff`. The WoL provider returns `{CanPowerOn: true, CanPowerOff: false, CanQueryStatus: false}`, and its `PowerOff` / `PowerStatus` are never called (if they are, they return an explicit `ErrUnsupported`).

#### Key Trade-offs

**A symmetric interface with Capabilities vs one interface per capability.** The alternative was to split `PowerOn`, `PowerOff`, and `PowerStatus` into three interfaces and let a provider implement only the ones it needs (type assertions in Go, mixins in other languages). But ONP's callers always decide dynamically to "turn this machine's power on or off". They look at the capability at run time, not at which interface a type satisfies at compile time. A single interface with Capabilities makes registration, lookup, and logging all simpler. The interface is narrow, so the cost of carrying unused methods (two for WoL: `PowerOff` and `PowerStatus`) is also small.

**Accepting WoL's asymmetry at the interface level.** By definition, WoL can only do `PowerOn`. It has no PowerOff and no PowerStatus. Instead of forcing an implementation such as "fake PowerOff = just an error" to hide this asymmetry, we have **Capabilities return false explicitly**. A model in which the caller looks at the capability and branches is the honest one.

**How shutdown-agent and `provider.PowerOff` share the work.** Phase 1 **always powers off through shutdown-agent** and does not call `provider.PowerOff`. The reason is consistency: if there is one way to power off, whichever provider is added, the operator has fewer variables to reason about. The in-cluster path (`systemctl poweroff` via the agent) is the safest one, on the assumption that the OS is working normally. `provider.PowerOff` is not simply left empty. It reserves a place for the **hard cut needed when a node is unresponsive and cannot be powered off through the in-cluster path** (IPMI chassis power off, for example). Phase 2 or later will enable it as a fallback.

**A discriminated union for provider config.** The shape is `Machine.spec.power.provider: wol` + `power.wol: {...}`. Adding a provider does not affect existing Machine objects, and CRD validation can enforce a oneOf based on the `provider` value. This follows standard Kubernetes convention (for example, how `Volume.spec` branches by source).

**Capabilities are static.** "Discover capabilities automatically by probing at run time" was also possible (for example, querying an IPMI server to check whether it supports PowerStatus). We made them static because this is an area where simplicity wins. WoL will never suddenly start to support PowerOff. The complexity of probing (timeouts, caching, invalidation) is expensive for what it gives.

### 3.5 Future Work

This is a **list** of the items after Phase 1. Each item gets its own mini doc for its design when the time comes. The "v1.0" section of [`ROADMAP.md`](../ROADMAP.md) (Korean) decides what goes into 1.0.

**Phase 2 (operability)**
- **Batch scheduling + bin-packing**: look at several pending Pods together and wake the smallest set of nodes.
- **`WhenUnderutilized` consolidation**: move workloads off nodes that are not full and power those nodes off.
- **IPMI provider**: full bidirectional control (all of PowerOn / PowerOff / PowerStatus).
- **Automatic retry of failed boots**: only if there is evidence that failures are frequent. For now the operator wakes the Machine again with `wake-now` (see "Ways Out of `Failed`" in 3.3).
- **Dry-run mode**: only log "I would have made this decision", with no actual wake or shutdown.

**Phase 3 (expansion)**
- **Redfish provider**: the BMC standard.
- **Script provider**: an escape hatch (user-defined shell scripts).
- **Node OS update window**: periodically wake nodes that are off, apply patches, and power them off again.
- **Multi-cluster** (optional): several clusters share the same pool of physical nodes.

The **hidden constraint** on the Phase 1 design is this: adding the items above must not break Phase 1's core interfaces (`PowerProvider`, the `NodePool` / `Machine` CRD schemas). For example, adding an IPMI provider must take no more than registering a new implementation of the `PowerProvider` interface, and adding `WhenUnderutilized` must take no more than extending the `disruption.consolidationPolicy` enum. If something looks likely to break, the right thing is to adjust it in advance, during Phase 1. The API sketch in this doc is the starting point for that check.

## 4. Alternatives Considered

We considered three other designs that could reasonably have met ONP's goals: workload-aware proactive wake-up, declarative CRDs, and a pluggable power provider, for on-prem physical nodes. The sections below briefly describe the trade-offs of each and why we rejected it.

### 4.1 Karpenter Fork

[Karpenter](https://karpenter.sh/) is an autoscaler in which the workload-aware and pluggable-provider patterns are already established. It has much of what we want: the NodePool/NodeClaim abstractions, fit simulation, and consolidation policies.

**Trade-off**: Karpenter's abstractions are deeply fitted to **the cloud's ephemeral node model**. `NodeClaim` assumes that a new VM is created from a catalog of instance types, and its lifecycle is provision → register → drain → delete. With long-lived physical nodes, the same Machine goes through `state=Off → Ready → Off` again and again (and so does the same Node object under the default, `nodeRetention: Retain`). Moving to that model would mean breaking the ephemeral assumption of `NodeClaim` itself. `nodeRetention: Delete` in 0.8.0 only deletes the Node object and lets it register again, as Karpenter does. The hardware and the Machine are still reused. On top of that, abstractions that mean nothing to us are built into the core, such as the instance type catalog, spot/on-demand, and the provisioner's capacity-type branching. We judged that tearing them out would cost more than starting from scratch. ONP does **use Karpenter's fit simulation algorithm as a reference, but rewrites the code**. That carries no license or compatibility burden, and the set of cases we handle is much smaller.

### 4.2 Cluster API + Custom Infrastructure Provider

This approach implements ONP as an infrastructure provider on top of the `Machine` / `MachineDeployment` model of [Cluster API (CAPI)](https://cluster-api.sigs.k8s.io/).

**Trade-off**: CAPI is a tool for **the whole machine lifecycle** (provision → bootstrap → join → decommission). ONP wants only the last stage of that lifecycle: "only the power of machines that have already joined". As a CAPI infra provider, ONP would have to fill most of the provision / bootstrap / join stages with no-ops, and the abstraction would obscure what is simple power management. Operators would have to answer questions like "why do I need an InfrastructureMachineTemplate?" There is also a practical problem: **the `Machine` CRD name conflict**. CAPI occupies `cluster.x-k8s.io/Machine`. If ONP introduces `onp.zzzinho.github.io/Machine`, the two objects live side by side in the same cluster and confuse operators. We keep open the option of renaming ours to something like `PhysicalMachine` in Phase 2. That decision is itself left over from considering this alternative.

### 4.3 Static Scripts + cron

The simplest alternative is Prometheus alerts + shell scripts + WoL/SSH, run periodically by cron.

**Trade-off**: this has the lowest starting cost. In a small homelab it actually works well. But as soon as it grows to a meaningful scale, you have to rebuild every operational safeguard in shell: declarative management, respect for PDBs, concurrency control, leader election, observability, and safe drains. At that point you are building a controller anyway. ONP treats these safeguards as first-class from the start.

## 5. Cross-cutting Concerns

### Security

Each of the three components has a different set of permissions. Every permission is limited to **the minimum that the component needs to do its own job**.

- **onp-shutdown-agent**: `privileged: true` and `hostPID` are needed to enter the namespaces of host PID 1 with `nsenter` and run the host's `systemctl poweroff`. Two measures control the blast radius. (a) The agent is isolated in a Pod Security Admission `privileged` namespace, so that other workloads do not slip in under the same PSA level. (b) Its RBAC allows only reading `Machine` and creating Events. It has cluster-wide list/watch permission, but the agent code filters so that it handles **only the Machine for its own host (`spec.nodeName == $NODE_NAME`)**, and it does not modify any Machine (power-off is a local command, and status updates are the controller's job).
- **onp-wol-agent**: `hostNetwork: true`. Its HTTP port is exposed on the host NIC. A `hostNetwork` Pod bypasses the CNI, so NetworkPolicy does not protect it. That is why the controller and the agent authenticate with a **shared bearer token** (a Secret that Helm generates and persists, injected into both sides). The agent rejects a request without the token with `401`. If auth is enabled and the token is empty, the agent refuses to start instead of serving without authentication (`--require-token`). Both sides trim whitespace around the token, and the comparison is constant-time. `MaxBytesReader` limits the payload. The agent has no permission other than sending magic packets, so even if the token leaks, the blast radius stops at "sending wake packets to arbitrary MACs".
- **onp-controller**: minimal RBAC, with Pod read, Pod eviction, Node read, patch (cordon, labels, taints), and delete (`nodeRetention: Delete`), PV and PVC get (to find the node that a volume is tied to), `NodePool` read, `Machine` read and patch, status updates on both, Event creation, and Lease (leader election) read-write. Phase 1 has no Secret access (WoL needs no credentials).

**Credentials for future providers**. When an IPMI / Redfish provider arrives, it will need BMC credentials. The principle is that **credentials stay inside the provider code**. The controller core does not see them. Concretely, each provider has a `Secret` reference in `Machine.spec.power.<provider>`, and RBAC is separated so that a provider implementation reads only its own Secret (to be detailed in the Phase 2 design).

### Observability

Operators must be able to observe ONP's behavior from the outside. ONP exposes it through three channels.

**Metrics (`/metrics`, Prometheus-compatible)**
- `onp_machines{pool, state}`: number of Machines by pool and state (gauge, collected at scrape time). Each pool exports all 6 states, zeros included, so that a "0 nodes Ready" alert does not evaluate to an empty result. A Machine in no pool has `pool="<none>"`, and one that matches several pools has `pool="<conflict>"`.
- `onp_scale_up_latency_seconds`: from an accepted power-on (`Booting`) to Node Ready (histogram).
- `onp_power_on_total{provider, result}`: counter of power-on commands issued. (Its counterpart, `onp_power_off_total`, does not exist in Phase 1. The power-off path is not `provider.PowerOff` but a local `poweroff` by shutdown-agent, so the agent emits a `PoweringOff` Event. We will add the metric in Phase 2, when provider-based hard cuts arrive.)
- `onp_drain_failure_total{reason}`: number of times a drain or shutdown did not finish cleanly, as a counter by reason (`drain_timeout` | `shutdown_timeout`).
- `onp_pending_unschedulable`: number of queued Pods that the system is aware of (gauge, collected at scrape time).

**Kubernetes Events**: emitted on the `Machine` / `NodePool` / related `Pod`. An operator must be able to follow the flow with `kubectl describe machine node-a01` alone.

When every reconcile finds the same condition again, ONP sends its Event less often (0.8.6). This applies to `PowerOnFailed`, `ScaleUpBlocked`, `ScaleUpFutile`, `NoFittingMachine`, `ScaleDownBlocked`, `NodeRetained`, `NodeDeleteFailed`, `DuplicateNode`, `PoolConflict`, `ReservedLabel`, and the `TemplateRejected` that comes from applying the template again to a `Failed` Machine. The first Event goes out at once, and so does one whose message has changed. The same Event (object, type, reason, message) does not go out again within 5 minutes. The reason is the budget of the client-go recorder. For each source, object, and Event type, the recorder sends the first 25 Events and after that only 1 every 5 minutes, whatever their reason and message. Up to 0.8.5, while power-on kept failing, a `PowerOnFailed` every 15 seconds used up the Machine's Warning budget in about 6 minutes. As a result, the `PowerOnTimeout` for the move to `Failed` at the 30-minute limit never reached the API server. When repeats match the period at which the budget refills (5 minutes), the budget refills by as much as one lasting condition uses, so the terminal Event that comes later and any changed message go out on the remaining budget. Each repeat that is sent restarts the Event's TTL on the API server (`--event-ttl`, 1 hour by default), so the Event remains for as long as the condition lasts. ONP does not reduce Events that report a state transition. If the same transition happens twice, two Events must remain so that the flow can be followed. So the count of an Event is not the number of attempts. Logs, `onp_power_on_total`, and the condition record each attempt. The memory that holds back repeats exists only in the controller process, so after a restart the first repeat goes out at once. The client-go budget also starts over on restart. No state decision reads this memory. **Rejected alternatives**: putting the reason and message into the correlator's spam key requires the deprecated `EventBroadcaster` option of the manager, and an Event whose message changes every time would go out with no budget. Wrapping the whole recorder to reduce the repeats of every Event would lose the Events of a transition that happens again within 5 minutes (wake → power-off → wake). A separate check for each Event would let the same problem come back with the next repeated Event.

**Status Conditions**: `Machine.status.conditions` follows the standard pattern, with `PowerOnSucceeded`, `DrainSucceeded`, and `Ready`. Each condition always has a `lastTransitionTime` and a `reason`.

### Disruption Safety

Scale-down is the operation with the highest risk of data loss. All of its safeguards are gathered in one place:

- **Automatic scale-down does not evict**: it powers off only empty nodes. If a Pod arrives on the node, it stops and the Machine returns to `Ready` (`ScaleDownAborted` Event). Only a drain that an operator requests with `onp.zzzinho.github.io/drain-now=true` evicts Pods.
- **Respect for PDBs**: ONP uses the Eviction API. Its handling of PDBs and of Pods without a controller is similar to `kubectl drain`, but not the same. By default, `kubectl drain` also refuses Pods with an `emptyDir` volume, and ONP does not. A managed Pod starts again on another node, and autoscalers commonly do the same. The data in that volume is lost.
- **Pods without a controller**: if ONP evicts a Pod that has no controller ownerReference, nothing creates it again. ONP treats it exactly like a `do-not-disrupt` Pod. It does not evict the Pod without force, and it does not power the node off while the Pod remains.
- **`minNodes` floor**: ONP refuses a scale-down that would take the pool below minNodes. The floor counts only `Ready` Machines whose Node is Ready too, read from the API without going through the cache (0.8.2). A member whose Node is NotReady will soon become `Off` through the node loss path.
- **`maxConcurrent`**: limits the number of nodes per pool that are going down at the same time (1 by default). It counts `Draining`, `ShuttingDown`, and Machines waiting on `drain-now`.
- **`onp.zzzinho.github.io/do-not-disrupt` annotation**: an opt-out per Node or Pod. If a node has a Pod with the annotation, DaemonSet and static Pods included, the node is not a scale-down candidate. A manual drain does not evict such a Pod (except with force) and does not power the node off while the Pod remains, so the Machine returns to `Ready` after the drain timeout.
- **`drain.timeoutSeconds`**: configurable, 300s by default. Only values of 20 or more are accepted. After a drain starts, it waits one poll (10 seconds) for the cordon to reach the scheduler. Only then does it evict and judge whether the node is empty, and after that it checks every 10 seconds. With anything shorter, even an empty node would time out and never power off. Validation cannot stop a value that was stored before CRD validation existed, so the controller also uses 20 seconds as its lower bound. If a short timeout took effect as is, a Machine in a pool with `consolidateAfter: 0` would go back and forth between `Draining` and `Ready` forever. Allow plenty of time if there are real evictions.
- **`drain.force`**: `false` by default. On timeout, the drain stops. `true` is an explicit opt-in per NodePool, and affects only a drain that an operator requests.

Every default is on the **conservative side**. The consistent principle is "no default silently loses data".

### Failure Modes

| Failure | Controller behavior | Notes |
| --- | --- | --- |
| Boot timeout (no Node Ready within `bootTimeout`) | While Booting, every reconcile (from 15 seconds after the boot starts) resends `PowerOn`. If there is still no Ready, `Machine.status.state = Failed` + Event | The node can still come up late for one boot timeout after `Failed`, so the Machine holds a `maxNodes` slot (0.8.4). During that time, the `ScaleUpBlocked` message on a blocked Pod gives the name of the Machine and the time the slot is released (0.8.5). If the Node becomes Ready, even late, the Machine becomes `Ready`. If the node stays off, the Machine waits for the operator's `wake-now` |
| Lost magic packet (WoL has no ack) | Same: only the Node Ready signal decides success | A principle for all providers |
| Drain hang (PDB and so on) | Uncordon (only a cordon that ONP set) + return to `Ready` + `DrainTimeout` Event (`onp_drain_failure_total{reason="drain_timeout"}`) | The messages of the Event and the condition list the remaining Pods and the reasons. `force=true` evicts even `do-not-disrupt` Pods and Pods without a controller, but still respects PDBs. If the node died during the drain, the Machine goes to `Off` through the node loss path after `Ready` |
| A Pod arrives after automatic scale-down starts | No eviction. Uncordon (only a cordon that ONP set) + return to `Ready` + `ScaleDownAborted` Event | Not counted as a failure. ONP powers the node off after it has been empty for `consolidateAfter` again. If the uncordon lands but the write of `Ready` fails, and the Pod then leaves, that drain does not continue once 10 seconds (the wait for the cordon to reach the scheduler) have passed since it started. Within the 10 seconds, ONP cordons the node again and the drain continues |
| Controller restart | Reconcile resumes, with `Machine.status` as the source of truth | A benefit of the CRD-driven state machine |
| onp-wol-agent unreachable (the power-on request itself returns an error) | Stay `Off`, `PowerOnFailed` Event + `PowerOnSucceeded=False`, retry every 15 seconds (an Event for the same error goes out every 5 minutes, 0.8.6). If it still fails after `--power-on-retry-timeout` (30 minutes by default) has passed since the first failure of this wake, `Failed` (reason `PowerOnTimeout`) + Event, and wake-now is removed (0.8.3) | During the retries the Machine holds a `maxNodes` slot, and the `ScaleUpBlocked` message gives its name. The node can still come on late for one boot timeout after `Failed`, so the Machine holds the slot, and the message gives its name and the time the slot is released (0.8.5). After that, the same as a boot timeout |
| onp-shutdown-agent unreachable / node does not power off | After the shutdown timeout (`--shutdown-timeout`, 5 minutes by default), `Failed` + Event (`onp_drain_failure_total{reason="shutdown_timeout"}`). If the Node becomes NotReady after that, the Machine goes to `Off` (NodeLost) after the grace period. Otherwise, only the operator's `wake-now` gets it out | Counts as a `maxNodes` slot while the node is on. Phase 2: provider.PowerOff hard-cut fallback |
| A Ready node goes NotReady for an external reason | After the grace period (`--node-loss-grace-period`, 1 minute by default), `Off` + Event. Scale-down does not pick this node to drain (its empty-node timer is cleared), and this path comes before a drain even if there is a manual `drain-now`. If the Node comes back within the grace period, a remaining `drain-now` starts the drain. If the Machine reaches `Off`, `drain-now` is removed (0.8.2) | Scale-up recovers the node naturally when there are pending Pods. The grace period prevents flapping. If ONP drained a node that is already off, it could not confirm the power-off, and the Machine would get stuck in `Failed` after the shutdown timeout |
| NotReady since before the power-off request (network partition and so on) | Not confirmed as `Off`. The NotReady transition must come after `shutdownStartTime` to be evidence that the node is off. `Failed` after the shutdown timeout. Even after that, the Machine does not move to `Off` if the Node went down before the failure | So that a node that is on but disconnected is not recorded as "off" |
| The node boots again during ShuttingDown | shutdown-agent does not power it off again (`PowerOffSkipped` Event) → `Failed` after the shutdown timeout | Decided by whether the host boot time (`/proc/stat` btime) is later than the request |
| Two or more Machines point to the same Node | All power actions stop + `DuplicateNode` Event, checked again every minute (the Event goes out every 5 minutes, 0.8.6) | `spec.nodeName` is immutable, so duplicates can arise only at creation |
| The API rejects the pool template (an invalid label value and so on) | `Failed` with `TemplateRejected` + Event (wake-now is removed). ONP applies the template again every minute, and once it is accepted, the Machine becomes `Ready`. ONP does not write status in the meantime | Taints are merged by key+effect, so a changed value is not rejected |
| The node is on but the Machine is `Off` | Adopt it as `Ready` without a power command + `Adopted` Event | Recovery after NodeLost, a manual power-on, a Machine created over a node that is already on |
| `spec.capacity` differs from the Node's allocatable | A `CapacityDrift` Warning Event only. Native resources are compared at Ready, declared extended resources at `Ready → Draining`. Memory within 1Mi counts as equal (0.8.6) | No automatic correction. Fit uses the smaller of the spec and the last reported value for native resources, but trusts the declaration for extended resources, so a warning about an extended resource means that the Machine may be woken for a device it cannot provide. If a drain starts before the device plugin registers (a manual drain-now right after Ready), the warning can be false, and a node that is never drained never has its extended resources compared |
| A woken node is Ready but its Pod cannot start yet | For 2 minutes after Ready (readySettle), ONP does not wake another Machine for the same Pod, and scale-down does not judge the node empty (0.8.2) | For example, a GPU device plugin that registers late. Both controllers use the same constant and the same reference (the `lastTransitionTime` of the Ready condition). The window is fixed, so a cause that blocks the Pod for longer counts as a futile wake, and ONP wakes the next Machine (3.3) |
| always-on label added to a node during a drain | Stop the drain, lift ONP's cordon, return to `Ready` + `DrainRefused` Event | shutdown-agent is not placed on always-on nodes either |

The principle is consistent: **ONP does not create ambiguous successes**. When in doubt, it moves the Machine to `Failed` and does not guess until the Node or a person gives the answer.

### Network

WoL is normally delivered as a broadcast within the same L2 segment. This physical constraint decides where wol-agent runs. The agent **must be on the same subnet as the target machines**.

```mermaid
flowchart LR
    Ctrl["onp-controller"]

    subgraph SubA["Subnet A (192.168.1.0/24)"]
        WolA["onp-wol-agent (A)"]
        M1["Machine a01..a08"]
    end

    subgraph SubB["Subnet B (192.168.2.0/24)"]
        WolB["onp-wol-agent (B)"]
        M2["Machine b01..b08"]
    end

    Ctrl -->|"WakeRequest(mac, subnet=A)"| WolA
    Ctrl -->|"WakeRequest(mac, subnet=B)"| WolB
    WolA ==>|L2 broadcast| M1
    WolB ==>|L2 broadcast| M2
```

Phase 1 assumes a **single subnet**. The wol-agent DaemonSet instance covers only one subnet. If you need more subnets, (a) deploy a separate wol-agent DaemonSet for each subnet, and (b) route on `Machine.spec.power.wol.subnet` (or an equivalent label) to choose which agent should send the wake. This structure does not break the Phase 1 interfaces. A mini doc will cover it in Phase 3.

### Leader Election

If two replicas reconciled at the same time, they could issue contradictory power commands for the same Machine, so only one is ever active. The default is one replica, and a standard `coordination.k8s.io/Lease` keeps only one active. One replica needs the Lease too. When a node loses contact with the API server, Kubernetes starts a new Pod on another node, but the old process on the lost node may still run. To shorten failover, run 2 to 3 replicas. With `controller.leaderElect: false`, the chart uses the `Recreate` strategy. The chart refuses to render more than one replica without leader election.
