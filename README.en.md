# ONP — On-Prem Node Provisioner

[한국어](README.md)

[![CI](https://github.com/zzzinho/on-prem-node-provisioner/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/zzzinho/on-prem-node-provisioner/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.27-00ADD8.svg)](go.mod)
[![API](https://img.shields.io/badge/API-onp.zzzinho.github.io%2Fv1alpha1-orange.svg)](api/v1alpha1)

ONP is a Kubernetes controller that wakes powered-off, on-prem physical nodes with Wake-on-LAN when you need them, and drains and powers them off when they are empty. It chooses which node to wake from the specs of the Pods that could not be scheduled, not from node utilization.

A cloud autoscaler creates and deletes VMs. ONP controls only the power of physical servers that have already joined the cluster.

## Features

- **Workload-driven scale-up.** ONP compares the nodeSelector, required node affinity, taint tolerations, and resource requests of pending Pods with what it knows about each powered-off node. It wakes only a node that the Pod can actually run on.
- **Safe scale-down.** ONP cordons and powers off only an empty node, and stops if a Pod arrives in the meantime. A drain that an operator requests removes Pods through the Eviction API, which respects PodDisruptionBudgets. If the drain does not finish, ONP returns the node to service instead of powering it off. If ONP cannot confirm that the node went down, it stops in `Failed`.
- **Declarative CRDs.** You declare policy in a `NodePool` and each physical node in a `Machine`. The state machine lives in `Machine.status`, so the controller resumes where it left off after a restart.
- **Replaceable power control.** Power-on sits behind the `PowerProvider` interface. Wake-on-LAN is the only implementation today.

## How it works

ONP has three components. A WoL magic packet is an L2 broadcast, so sending one needs the host network. Powering off a node needs a privileged command on that node. Adding both to the controller would give it too many privileges, so they run separately.

```mermaid
flowchart LR
  crd[("Machine / NodePool<br/>(onp.zzzinho.github.io/v1alpha1)")]
  subgraph cp["Always-on node (onp.zzzinho.github.io/always-on=true)"]
    ctrl["onp-controller<br/>Deployment"]
    wol["onp-wol-agent<br/>DaemonSet · hostNetwork"]
  end
  subgraph mn["Managed node (onp.zzzinho.github.io/managed=true)"]
    sd["onp-shutdown-agent<br/>DaemonSet · privileged"]
  end
  ctrl -->|"watch / update"| crd
  ctrl -->|"HTTP POST /wake (bearer token)"| wol
  wol -->|"WoL magic packet (L2 broadcast)"| mn
  sd -->|"watch its own node's Machine"| crd
  sd -->|"nsenter systemctl poweroff"| mn
```

| Component | Deployed as | What it does |
|---|---|---|
| `onp-controller` | Deployment | Watches `Pod`, `Node`, `Machine`, and `NodePool` objects and runs the state machine. It chooses which nodes to wake and power off, and runs the drain. |
| `onp-wol-agent` | DaemonSet, `hostNetwork: true` | Receives `POST /wake` and sends a magic packet to its own L2 segment. It does not use the Kubernetes API. |
| `onp-shutdown-agent` | DaemonSet, `privileged: true`, `hostPID: true` | Runs `systemctl poweroff` on the host when its own node's `Machine` becomes `ShuttingDown`. |

The controller and the shutdown-agent do not talk to each other directly. They coordinate through `Machine.status`.

### Machine states

```mermaid
stateDiagram-v2
  [*] --> Off
  Off --> Booting: wake (pending Pod or onp.zzzinho.github.io/wake-now)
  Booting --> Ready: Node Ready
  Off --> Ready: Node is already Ready (adopt)
  Off --> Failed: power-on keeps failing / template rejected
  Booting --> Failed: boot timeout / template rejected
  Ready --> Draining: empty node (or onp.zzzinho.github.io/drain-now)
  Ready --> Off: NotReady for a reason outside ONP (after the node-loss grace)
  Draining --> ShuttingDown: all Pods are gone
  Draining --> Ready: drain timeout, or a Pod arrived during automatic scale-down (uncordon)
  ShuttingDown --> Off: Node confirmed NotReady
  ShuttingDown --> Failed: shutdown timeout
  Failed --> Ready: Node becomes Ready late (except after shutdown timeout)
  Failed --> Off: onp.zzzinho.github.io/wake-now, or Node NotReady after the failure (except after boot timeout or power-on failure)
```

`Failed` means one of two things. Either ONP cannot tell whether the host is on or off, or the host is on but its Node does not accept the pool's template. When the Node's status gives the answer, ONP leaves `Failed` on its own. If you set `onp.zzzinho.github.io/wake-now`, ONP wakes the node again whatever the cause of the failure. You never need to edit `Machine.status` by hand (see [Troubleshooting](#troubleshooting)).

### Scale-up

1. A Pod cannot be scheduled (`Unschedulable`).
2. The controller looks at the Machines in `Off` and chooses a node that the Pod can run on. It judges a powered-off node by `Machine.spec.capacity`, `Machine.spec.labels`, and `NodePool.template`.
3. The controller checks `maxNodes` and `cooldown.scaleUp`, then sets `onp.zzzinho.github.io/wake-now` on the chosen Machine. The Machine controller sees the annotation and asks the wol-agent to wake the node. If the request is accepted, the Machine moves to `Booting`. If the request fails, the Machine stays in `Off` and the controller retries.
4. When the Node becomes Ready, the controller moves the Machine to `Ready`, applies the labels and taints of the pool's template to the Node, and removes any cordon that ONP placed during an earlier scale-down.

The fit check is a simulation, and kube-scheduler makes the actual placement. The fit check does not consider preferred affinity, inter-Pod affinity or anti-affinity, topology spread, host ports, or volume count limits. If a PVC that the Pod uses does not exist yet, ONP wakes no node.

So a Pod may not land on the node that was woken for it. If the node has been Ready and free of other workloads for 2 minutes and the Pod is still pending, ONP does not wake that node for that Pod for 1 hour. If the node is powered off before the 2 minutes are up, the time it was free counts toward the next wake. If another node fits, ONP wakes that one. Each time the same node is woken in vain again, the time doubles, up to 24 hours. When there is no other node to wake or to wait for, the Pod gets a `ScaleUpFutile` Event. ONP keeps this record only in the controller's memory, so after a controller restart it may wake each node for that Pod once more.

### Scale-down

1. When a `Ready` node has no Pods other than DaemonSet and static Pods, the controller checks that it stays empty for `consolidateAfter`. A node that became Ready less than 2 minutes ago and a Machine whose Node is NotReady are not candidates.
2. The controller checks `minNodes`, `maxConcurrent`, `cooldown.scaleDown`, and `onp.zzzinho.github.io/do-not-disrupt`.
3. It cordons the node (`Draining`) and checks 10 seconds later that the node is still empty. If a Pod arrived before the cordon took effect, ONP does not evict it. ONP removes the cordon that it placed and returns the Machine to `Ready` (`ScaleDownAborted` Event).
4. It moves the Machine to `ShuttingDown`, and the shutdown-agent powers off the host. When the Node becomes NotReady, the Machine is `Off`.

To power off a node that runs Pods, set `onp.zzzinho.github.io/drain-now=true` on the Machine. Only this drain removes Pods, through the Eviction API. Unless `drain.force` is set, it does not evict Pods with `onp.zzzinho.github.io/do-not-disrupt` or Pods without a controller (Pods that nothing creates again, such as one made with `kubectl run`). It does evict Pods with an `emptyDir` volume, and the data in that volume is lost. If you set the annotation while an automatic scale-down is in progress, the drain is yours from then on.

For the detailed design and failure modes, see [`docs/DESIGN.en.md`](docs/DESIGN.en.md).

## Requirements

- **Kubernetes 1.25 or later.** The validation rules in the CRDs use CEL, which is on by default from 1.25.
- **Nodes that have already joined.** ONP does not install an OS or kubelet, and does not join nodes to the cluster. A node that ONP wakes and powers off must have joined once, and its kubelet must report Ready again after power-on. The images support linux/amd64 and linux/arm64.
- **At least one always-on node.** The controller and the wol-agent run on this node. The control plane node usually takes this role. The wol-agent opens TCP port 9119 on the host, so the port must be free (`wolAgent.port` changes it).
- **One L2 segment.** The always-on nodes and the nodes to wake must be on the same network, within reach of the same broadcast. Magic packets do not cross routers. If you have several always-on nodes, this applies to all of them, because the controller's request can go to the wol-agent on any of them.
- **Wake-on-LAN.** WoL must be enabled in the BIOS/UEFI and on the NIC of each node you want to wake.
- **systemd hosts.** The shutdown-agent powers off a host with the host's `systemctl poweroff`.
- **Privileged Pods allowed.** The shutdown-agent is privileged. If your cluster enforces Pod Security Admission, the installation namespace must allow `privileged`.
- **Helm 3.8 or later.** The chart comes from an OCI registry.

## Quick start

> [!WARNING]
> ONP also powers off nodes that it did not power on. When you create a `Machine` for a node, ONP manages the node even if it was already on. If its pool has automatic scale-down and the node is empty, ONP powers it off. A node that runs only DaemonSet Pods and static Pods counts as empty.
>
> If WoL does not work, a person has to power the node on again. So the steps below start with automatic scale-down off (`consolidateAfter` is not set). You turn it on after you see the node come back through WoL.

### 1. Check WoL

Before you install ONP, check that a magic packet powers on a node that is off. On the node to wake, find the MAC address of the NIC and its WoL setting. A setting that you change with `ethtool` can be lost after a reboot, so make it persistent on the host.

```bash
ip -br link                          # NIC names and MAC addresses
sudo ethtool <nic> | grep Wake-on    # must show "Wake-on: g". If not: sudo ethtool -s <nic> wol g
```

[`wol-probe`](cmd/wol-probe/main.go) sends one magic packet with the same code as the wol-agent. Build it with Go and copy it to the always-on node. You can also use the `wakeonlan` package of your distribution.

```bash
git clone https://github.com/zzzinho/on-prem-node-provisioner.git && cd on-prem-node-provisioner
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/wol-probe   # for the architecture of the always-on node
```

Empty the node. `kubectl drain` fails if a Pod uses `emptyDir` or has no controller. Deal with those Pods first, and go on only after the drain succeeds.

```bash
kubectl drain worker-1 --ignore-daemonsets
```

Power off the node. Wait until the Node is `NotReady` and the machine is really off. A packet that arrives during the shutdown can be lost, and the Node still shows `Ready` for about a minute after the power is off.

```bash
ssh -t worker-1 sudo systemctl poweroff
kubectl get node worker-1 -w         # until it is NotReady
```

Send the packet from the always-on node. When the Node changes from `NotReady` to `Ready`, remove the cordon.

```bash
./wol-probe aa:bb:cc:dd:ee:ff        # on the always-on node
kubectl get node worker-1 -w         # until it is Ready
kubectl uncordon worker-1
```

WoL has no response, so `wake packet sent` only means that the packet left. If the node does not come up, pass the broadcast address of its subnet, as in `./wol-probe aa:bb:cc:dd:ee:ff 192.0.2.255`. If the node comes up only this way, use that address as `broadcastAddress` in step 4. Some NICs stop responding after they are off for a long time, so check once more after a night off.

### 2. Label the nodes

```bash
# A node that must stay on. The controller and the wol-agent run here, and ONP does not power it off.
# Add the label to every control plane node.
kubectl label node <always-on-node> onp.zzzinho.github.io/always-on=true

# A node that ONP wakes and powers off. The shutdown-agent is placed by this label.
kubectl label node worker-1 onp.zzzinho.github.io/managed=true
```

> In a pool with `nodeRetention: Delete`, labels that you add to a Node by hand are deleted with the Node when ONP powers it off. Declare `onp.zzzinho.github.io/managed=true` in `NodePool.spec.template.labels` (or `Machine.spec.labels`) as well. Without it, the shutdown-agent does not run on the node after the next wake, and the next scale-down ends in `Failed` after the shutdown timeout.

### 3. Install with Helm

```bash
kubectl create namespace onp-system
# If your cluster enforces Pod Security Admission
kubectl label ns onp-system pod-security.kubernetes.io/enforce=privileged

helm install onp oci://ghcr.io/zzzinho/charts/onp --version 0.11.0 -n onp-system
kubectl -n onp-system get deploy,ds,pods
```

Check that the controller and the wol-agent are Running. The shutdown-agent runs only while a node with `onp.zzzinho.github.io/managed=true` is on.

### 4. Write a NodePool and a Machine

For `capacity`, use the allocatable of the Node, not the size of the hardware. Allocatable leaves out what the kubelet reserves, and it is the size that the scheduler uses. Read it while the node is on.

```bash
kubectl get node worker-1 -o jsonpath='{.status.allocatable}'
```

```yaml
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: NodePool
metadata:
  name: edge
spec:
  minNodes: 0                    # scale-down floor (ONP does not wake nodes to reach it)
  maxNodes: 5                    # nodes that may be powered on at most (unlimited if omitted)
  machineSelector:
    matchLabels: { onp.zzzinho.github.io/pool: edge }
  template:
    labels: { onp.zzzinho.github.io/pool: edge }  # labels for the woken Node, also used in the fit check
  disruption:
    consolidationPolicy: WhenEmpty
    # consolidateAfter: 5m       # no automatic scale-down if unset. You turn it on in step 6
    maxConcurrent: 1
  cooldown:
    scaleUp: 30s
    scaleDown: 5m
  drain:
    timeoutSeconds: 300
    force: false
  nodeRetention: Retain
---
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: Machine
metadata:
  name: worker-1
  labels: { onp.zzzinho.github.io/pool: edge }  # must match the machineSelector of the pool above
spec:
  nodeName: worker-1             # name of the Node that this Machine maps to
  capacity: { cpu: "8", memory: 31Gi }  # allocatable of the Node, used in the fit check while it is off
  power:
    provider: wol
    wol:
      macAddress: "aa:bb:cc:dd:ee:ff"
      # broadcastAddress: 192.0.2.255  # IPv4 address (add a port as in :7). 255.255.255.255 if omitted
```

```bash
kubectl apply -f nodepool-and-machine.yaml
kubectl get nodepools,machines   # the Machine of a node that is on soon becomes Ready
```

`Machine` and `NodePool` are cluster-scoped resources. `kubectl apply` rejects invalid values, such as a malformed MAC address or duration, or `minNodes` > `maxNodes`. The rules are in the configuration tables below and in `kubectl explain nodepool.spec`. Annotated examples are in [`config/samples/`](config/samples/).

### 5. Power the node off and on

Power off the node. ONP evicts the Pods on the node first. The `emptyDir` data of those Pods is lost. The shutdown-agent does the power-off, so first check that it is Running on worker-1.

```bash
kubectl -n onp-system get pods -o wide --field-selector spec.nodeName=worker-1
kubectl annotate machine worker-1 onp.zzzinho.github.io/drain-now=true
kubectl get machines -w          # Ready → Draining → ShuttingDown → Off
```

If the Machine returns to `Ready`, ONP could not remove some Pods. The `DrainTimeout` Event in `kubectl describe machine worker-1` gives the reason. If the node comes back on right after `Off`, the evicted Pods had no other node to run on, and ONP woke the node for them.

Create a Pod that requires the node. The node wakes up.

```bash
kubectl apply -f - <<'EOF'
apiVersion: apps/v1
kind: Deployment
metadata: { name: demo }
spec:
  selector: { matchLabels: { app: demo } }
  template:
    metadata: { labels: { app: demo } }
    spec:
      nodeSelector: { onp.zzzinho.github.io/pool: edge }
      containers: [{ name: demo, image: nginx }]
EOF
kubectl get machines -w          # Off → Booting → Ready
```

To wake a node without a Pod, use `kubectl annotate machine worker-1 onp.zzzinho.github.io/wake-now=true`. If the node does not come up, see [Troubleshooting](#troubleshooting).

### 6. Turn on automatic scale-down

After the node came back through WoL, uncomment `consolidateAfter: 5m` in the NodePool and apply the file again. From now on, ONP powers off empty nodes in this pool. Delete `demo`, and the node powers off after `consolidateAfter`.

```bash
kubectl apply -f nodepool-and-machine.yaml
kubectl delete deployment demo
kubectl get machines -w          # Ready → Draining → ShuttingDown → Off
```

### Build the images yourself (optional)

To use your own images instead of the public ones, clone the repository and push the images to a registry that your cluster can pull from. `PLATFORM` defaults to `linux/amd64`. If you have arm64 nodes, set it to `linux/arm64` or `linux/amd64,linux/arm64`. `TAG` defaults to the chart's `appVersion`.

```bash
make docker-push REGISTRY=<your-registry>/onp PLATFORM=linux/amd64
helm install onp ./charts/onp -n onp-system \
  --set image.registry=<your-registry> --set image.repository=onp
```

The chart pulls images from `<image.registry>/<image.repository>/<component>:<tag>`. If your registry requires authenticated pulls, create a Secret in the installation namespace and pass `--set "imagePullSecrets[0].name=<secret>"`.

## Configuration

### Operating policy

ONP's defaults avoid silent data loss. When ONP cannot tell whether a node is off, it stops in `Failed`. You must turn on destructive behavior explicitly.

| Setting | Where | Behavior |
|---|---|---|
| `minNodes` | NodePool | ONP refuses a scale-down that would take the pool below this number of powered-on nodes. A Machine whose Node is NotReady does not count as powered on. Default 0. A value greater than `maxNodes` is rejected. |
| `maxNodes` | NodePool | ONP refuses a scale-up that would take the pool above this number. No limit if omitted. Must be at least `minNodes`. |
| `disruption.consolidationPolicy` | NodePool | Only `WhenEmpty` is supported. |
| `disruption.consolidateAfter` | NodePool | A node must stay empty for this long before ONP powers it off. **There is no automatic scale-down unless you set this together with `consolidationPolicy`.** The timer starts when the Node is Ready and 2 minutes have passed since the Machine became Ready. The 2 minutes let the scheduler place the Pod that caused the wake. Only the Go duration format (`90s`, `1h30m`, `1.5h`, `0`) is accepted. `5 minutes`, `1d`, and negative values are rejected. |
| `disruption.maxConcurrent` | NodePool | Number of nodes in the pool that ONP drains at the same time. Default 1. |
| `cooldown.scaleUp` / `cooldown.scaleDown` | NodePool | Minimum interval between wake / power-off decisions in the pool. Uses the same duration format as `consolidateAfter`. |
| `drain.timeoutSeconds` | NodePool | If a drain does not finish within this time, ONP stops it, removes the cordon that ONP placed, and returns the Machine to `Ready` (`DrainTimeout` Event). Default 300. **Must be at least 20.** A drain waits 10 seconds after the cordon and then checks every 10 seconds, so with a shorter timeout ONP could not power off even an empty node. Real evictions take time, so set a larger value. |
| `drain.force` | NodePool | If `true`, a drain started with `onp.zzzinho.github.io/drain-now=true` also evicts Pods with `onp.zzzinho.github.io/do-not-disrupt` and Pods without a controller. Nothing creates a Pod without a controller again. ONP still respects PDBs. Automatic scale-down evicts no Pods, whatever this value is. Default `false`. |
| `nodeRetention` | NodePool | If `Delete`, ONP deletes the Node object of a node that it powered off, and the kubelet registers it again on the next boot. ONP does not delete the Node of a node that went down for a reason outside ONP, of a `Failed` Machine, or of a node that a cluster operator marked with a cordon, do-not-disrupt, or always-on. Node labels that you added by hand are deleted with the Node, so declare them in `template.labels` or `Machine.spec.labels`. Default `Retain`. |
| `template.labels` / `template.taints` | NodePool | Applied when a woken Node becomes Ready. `Machine.spec.labels` overrides the same key. ONP does not apply `onp.zzzinho.github.io/always-on`. A taint needs a non-empty key and an effect of `NoSchedule`, `PreferNoSchedule`, or `NoExecute`. |
| `onp.zzzinho.github.io/always-on=true` | Node label | Excludes the node from scale-down. The controller and the wol-agent are placed on it. |
| `onp.zzzinho.github.io/do-not-disrupt=true` | Node / Pod annotation | On a Node, it excludes the node from automatic scale-down. On a Pod, ONP treats the Pod's node as not empty, and a manual drain does not remove the Pod either (unless `force` is set). The same applies to a Pod without a controller, even without this annotation. |

### Machine input validation

| Field | Rule |
|---|---|
| `nodeName` | Must not be empty. |
| `power.wol` | Required when `power.provider` is `wol`. |
| `power.wol.macAddress` | Six octets, all separated by `:` or all by `-`. A mix such as `aa:bb-cc:…` is rejected. |
| `power.wol.broadcastAddress` | Omitted, or an IPv4 address (`192.168.1.255`, or `192.168.1.255:7` with a port). IPv6 addresses and host names are rejected. |
| `capacity` | Negative quantities (`cpu: -1`, `memory: "-1Gi"`) are rejected. At most 64 entries. |

### Controller behavior (Helm values)

| Key | Default | Description |
|---|---|---|
| `image.registry` / `image.repository` / `image.tag` | `ghcr.io` / `zzzinho` / `""` | Image path. An empty tag means the chart's `appVersion`. |
| `imagePullSecrets` | `[]` | Pull Secrets for a private registry (`- name: <secret>`). The chart sets them on every ONP Pod. |
| `controller.bootTimeout` | `10m` | If a woken node is not Ready within this time, its Machine moves to `Failed`. Until then, ONP keeps resending the wake. The node may still come up late, so the Machine keeps its `maxNodes` slot for another `bootTimeout` after `Failed`, then releases it. |
| `controller.powerOnRetryTimeout` | `30m` | If the power-on request itself keeps failing for this long (the wol-agent is down or the token does not match, for example), the Machine moves to `Failed`. Until then, ONP retries every 15 seconds. The last request may have reached the node, so the Machine keeps its `maxNodes` slot for `bootTimeout` after `Failed`, then releases it. The controller does not start if this value is 0 or less. |
| `controller.shutdownTimeout` | `5m` | If a node that ONP told to power off does not become NotReady within this time, its Machine moves to `Failed`. While the Node is Ready, ONP does not try to power it off again and waits for a person to act. If the Node becomes NotReady after this failure, ONP moves the Machine to `Off`, and wakes it again if there is a pending Pod. |
| `controller.nodeLossGracePeriod` | `1m` | If the Node of a Ready node stays NotReady for this long, ONP treats the Machine as `Off` so that it can be woken again. The same applies to a node that becomes NotReady after its Machine moved to `Failed` with `ShutdownTimeout` or `TemplateRejected`. |
| `controller.replicas` / `controller.leaderElect` | `1` / `true` | Keep it on even with one replica. When a node stops answering, Kubernetes starts a new controller on another node, but the old one may still be running. The Lease keeps only one of them active. More than one replica requires it. |
| `controller.resources` | memory limit `128Mi` | Raise the memory limit on clusters with thousands of Pods. The peak usage measured with 8,000 Pods was 110 to 135 MiB. Over the limit, the controller restarts again and again (`OOMKilled`). |
| `wolAgent.port` | `9119` | Must be 1024 or higher. Port of the wol-agent. The agent listens on it on the host network, and the Service and the controller use the same number. |
| `wolAgent.auth.enabled` | `true` | Bearer token authentication between the controller and the wol-agent. The chart creates the token Secret and keeps it across upgrades. |
| `wolAgent.auth.existingSecret` | `""` | Use this for a Secret that you created yourself (key `token`). Renderers that cannot query the cluster, such as `helm template` and Argo CD, generate a new token on every render, so set this value there. |
| `shutdownAgent.nodeSelector` | `onp.zzzinho.github.io/managed: "true"` | Nodes that run the shutdown-agent. |
| `placement.nodeSelector` | `onp.zzzinho.github.io/always-on: "true"` | Nodes that run the controller and the wol-agent. |
| `placement.tolerations` | the two control plane taints | Tolerations of the controller and the wol-agent. Add any other taint of your always-on nodes here. With `operator: Exists` and no `key`, the controller does not move away from a dead node. |

All values are in [`charts/onp/values.yaml`](charts/onp/values.yaml).

### Upgrading

If you upgrade from 0.9.0 or earlier, follow [Moving from 0.9.0 or earlier to 0.10](docs/upgrade-from-0.9.en.md) instead of the commands below.

Apply the CRDs first, and then upgrade the chart. Helm installs the CRDs in `crds/` only on the first install and does not update them during `helm upgrade`. With old CRDs, the API server does not store the fields that only the new controller knows (`unknown field` in the log), and part of the state machine may not work.

```bash
helm show crds oci://ghcr.io/zzzinho/charts/onp --version <version> | kubectl apply -f -
helm upgrade onp oci://ghcr.io/zzzinho/charts/onp --version <version> -n onp-system
```

- Pass the same values that you used for the installation (`--set` or `-f <values file>`) again. Do not use `--reuse-values`. It also passes the defaults of the old chart, so rendering fails if the new chart removed a key.
- If a controller runs with `controller.leaderElect: false`, scale it down before `helm upgrade` with `kubectl -n onp-system scale deploy/onp-controller --replicas=0`. That controller does not look at the Lease, so it could power nodes on and off at the same time as the new one. If Helm 4 fails with a conflict on `.spec.replicas`, add `--force-conflicts`.
- When you upgrade from 0.10.0, the metric `onp_nodes_total` becomes `onp_machines`. The labels and values stay the same. Change the name in your dashboards and alerts. The controller-runtime metric `workqueue_depth` gains a `priority` label.
- If you deploy with Argo CD, it syncs `crds/` too, so you do not apply the CRDs separately. The CRDs carry `argocd.argoproj.io/sync-options: Prune=false`, so Argo CD does not prune them even if you switch to a revision without the CRD files. (Deleting the CRDs would delete every Machine and NodePool.)

### Uninstalling

After you remove ONP, nothing wakes a node that is off or removes a cordon that ONP placed. Power on every node before you uninstall.

**1. Turn off automatic scale-down and power on every node.** ONP removes its own cordon when a node comes up.

```bash
kubectl get nodepools.onp.zzzinho.github.io -o name \
  | xargs -I{} kubectl patch {} --type=merge -p '{"spec":{"disruption":{"consolidateAfter":null}}}'
kubectl annotate machines.onp.zzzinho.github.io --all onp.zzzinho.github.io/wake-now=true --overwrite
kubectl get machines.onp.zzzinho.github.io -w   # until all are Ready
kubectl get nodes                               # all Ready, no SchedulingDisabled
```

If a node that never comes up is still cordoned, run `kubectl uncordon <node>` after step 2.

**2. Remove ONP.** `helm uninstall` keeps the CRDs, the Machines, and the NodePools.

```bash
helm uninstall onp -n onp-system --wait
```

If you plan to install ONP again, stop here. When you install it again, apply the CRDs of the new version first, as in [Upgrading](#upgrading). Helm skips CRDs that already exist.

**3. Remove the CRDs and the labels.** Deleting the CRDs also deletes every Machine and NodePool, and you cannot undo it. If you need them, back them up first with `kubectl get machines.onp.zzzinho.github.io,nodepools.onp.zzzinho.github.io -o yaml`.

```bash
kubectl delete crd machines.onp.zzzinho.github.io nodepools.onp.zzzinho.github.io
kubectl label node --all onp.zzzinho.github.io/always-on- onp.zzzinho.github.io/managed- onp.zzzinho.github.io/pool-
kubectl annotate node --all onp.zzzinho.github.io/do-not-disrupt- onp.zzzinho.github.io/cordoned-by-onp-
kubectl delete namespace onp-system   # only if nothing else is in it
```

Other labels and taints that came from `template.labels`, `template.taints`, or `Machine.spec.labels` stay on the Nodes. Remove them by hand if you do not need them.

## Observability

The controller exposes Prometheus metrics at `:8080/metrics`.

| Metric | Type | Description |
|---|---|---|
| `onp_machines{pool,state}` | gauge | Number of Machines by pool and state. In 0.10.0 the name is `onp_nodes_total` |
| `onp_scale_up_latency_seconds` | histogram | Time from power-on to Node Ready |
| `onp_power_on_total{provider,result}` | counter | Number of power-on commands (`result`: `success`, `error`) |
| `onp_drain_failure_total{reason}` | counter | Number of failed drains and power-offs (`reason`: `drain_timeout`, `shutdown_timeout`) |
| `onp_pending_unschedulable` | gauge | Number of unschedulable Pods waiting for a node |

You can follow the progress through Events.

```bash
kubectl describe machine worker-1
kubectl get events --field-selector involvedObject.kind=Machine
```

Main Event reasons: `ScaleUp`, `ScaleUpBlocked`, `ScaleUpFutile`, `NoFittingMachine`, `Waking`, `PowerOnFailed`, `PowerOnTimeout`, `Adopted`, `Ready`, `Uncordoned`, `ScaleDown`, `ScaleDownBlocked`, `ScaleDownAborted`, `Draining`, `DrainSucceeded`, `DrainTimeout`, `DrainRefused`, `PoweringOff`, `PowerOffSkipped`, `PowerOffFailed`, `PoweredOff`, `NodeLost`, `BootTimeout`, `TemplateRejected`, `ShutdownTimeout`, `NodeDeleted`, `NodeRetained`, `NodeDeleteFailed`, `CapacityDrift`, `DuplicateNode`, `PoolConflict`, `ReservedLabel`, `InvalidSelector`. The list leaves out only `Membership`, an informational Event that is sent when the size of a pool changes. `scripts/check-event-reasons.sh` checks this list against the code.

Some Events report a condition that the controller finds again on every check (`PowerOnFailed`, `ScaleUpBlocked`, `ScaleUpFutile`, `NoFittingMachine`, `ScaleDownBlocked`, `NodeRetained`, `NodeDeleteFailed`, `DuplicateNode`, `PoolConflict`, `ReservedLabel`, and `TemplateRejected` after `Failed`). The controller sends such an Event immediately the first time and whenever its message changes, and then every 5 minutes while the condition lasts. The count of an Event is therefore not the number of attempts. For the number of attempts, use the logs and `onp_power_on_total{result="error"}`. On a cluster where the kube-apiserver's `--event-ttl` is shorter than 5 minutes, the Event may disappear briefly before it is sent again.

## Troubleshooting

- **A node does not wake up**
  - First look at the Pod's Events with `kubectl describe pod <name>`. They say why ONP did not wake a node.
    - `NoFittingMachine`: there is no Machine to wake for this Pod. The Event gives the reason for each Machine, up to five of them: a resource that is too small, a label or taint that does not match, a PVC that does not exist, already on, being powered off, or `Failed`.
    - `ScaleUpBlocked`: a Machine fits, but its pool is at `maxNodes`.
    - `ScaleUpFutile`: the woken node was free but the Pod did not land on it, and there is no other Machine to wake or to wait for. For a Machine that was woken in vain, the Event gives the time until which ONP does not wake it again. For the other Machines, it gives the reason why they cannot be woken. It names up to five Machines in all, the ones woken in vain first. Find the cause in the Pod's `FailedScheduling` Event (an unbound PVC, topology spread, or inter-Pod affinity, for example) and fix it. To wake a node before that time, recreate the Pod or set `onp.zzzinho.github.io/wake-now` on a Machine.
  - If the Pod has no Event from ONP, look at `kubectl get nodepools,machines --show-labels`. ONP sends no Event on the Pod in these cases:
    - The `PodScheduled` condition of the Pod is not `False` with reason `Unschedulable`. For example, the scheduler has not tried the Pod yet, the Pod still has a scheduling gate, or the scheduler hit an error (`SchedulerError`). ONP does not look at such Pods.
    - There is no NodePool or no Machine, or no pool's `machineSelector` matches the labels of a Machine. If the selector itself is invalid, the NodePool has an `InvalidSelector` Event.
    - The pool that has a fitting Machine waits for `cooldown.scaleUp`. ONP does not wake a Machine of that pool until the cooldown has passed since the time in `kubectl get nodepool <name> -o jsonpath='{.status.lastScaleUpTime} {.spec.cooldown.scaleUp}'`.
    - A fitting Machine is already on its way up for another Pod, or became `Ready` less than 2 minutes ago.
  - If the wake request itself fails (the wol-agent is unreachable or the token does not match, for example), the Machine stays in `Off` and you see a `PowerOnFailed` Event. The controller retries every 15 seconds. (`PowerOnFailed` for the same error is sent every 5 minutes.) If the request still fails when `controller.powerOnRetryTimeout` (default 30 minutes) has passed since the first failure of this wake, the controller moves the Machine to `Failed` (reason `PowerOnTimeout`) and removes wake-now. The last error stays in the message of the `PowerOnSucceeded` condition.
  - Check that WoL is enabled on the NIC (`ethtool <nic> | grep Wake-on` shows `g`). This setting can be lost after a reboot, so make it persistent on the host.
  - Check that the node that runs the wol-agent and the target node are on the same L2 segment.
  - Some NICs (for example, the Realtek RTL8125B) have been observed not to respond to magic packets after they are off for a long time. This is a property of the NIC and its firmware that ONP cannot fix. ONP moves the Machine to `Failed` after the boot timeout.
  - It does not matter if the node blocks ICMP. ONP judges by Node Ready, not by ping.
- **Pods are not scheduled on a woken node**
  - Check that the Node has the labels that the Pod requires. ONP adds only the labels that you declare in `template.labels` and `Machine.spec.labels`, and does not remove labels that you added by hand.
  - If the node is still cordoned, check who cordoned it. ONP removes only a cordon that it placed itself (`onp.zzzinho.github.io/cordoned-by-onp` annotation).
- **`CapacityDrift` warning**: `Machine.spec.capacity` differs from the allocatable that the Node reports. ONP does not correct it. Check `kubectl get node <name> -o jsonpath='{.status.allocatable}'` and update the spec to match.
  - ONP compares native resources such as cpu and memory when a woken node becomes Ready. On the same machine, memory varies by a few Ki from boot to boot, so ONP does not warn about a difference of up to 1Mi.
  - ONP compares extended resources such as `nvidia.com/gpu` when the node enters `Draining`, because device plugins register after the Node becomes Ready. This warning means that the device never appeared while the node was on, or that the number differs. The fit check trusts the extended resources that you declare, so a Pod that requests a device the Machine cannot provide may wake it. If that Pod does not land on the node, the `ScaleUpFutile` rule makes the wakes less frequent.
- **Automatic scale-down does not happen**
  - Check that `disruption.consolidationPolicy: WhenEmpty` and `consolidateAfter` are both set.
  - If `minNodes` or `maxConcurrent` blocks it, the `ScaleDownBlocked` Event gives the reason. `onp.zzzinho.github.io/always-on`, `onp.zzzinho.github.io/do-not-disrupt`, and `cooldown.scaleDown` block it without an Event.
  - If a Pod arrives on a node that ONP is about to power off, ONP records a `ScaleDownAborted` Event and returns the Machine to `Ready`. This is not a failure, so `onp_drain_failure_total` does not count it. ONP powers off the node after it has been empty for `consolidateAfter` again.
  - If ONP cannot cordon an empty node (for example, an admission webhook refuses the change to the Node), it also records `ScaleDownAborted`, and the message contains `not cordoned`. The reason for the refusal is in the `cordon node` error in the controller log. Until you fix the cause, this repeats at the interval of `consolidateAfter` and `cooldown.scaleDown`.
- **The shutdown-agent does not run**: check that the node has `onp.zzzinho.github.io/managed=true` and that the namespace allows privileged Pods.
- **A Machine is `Failed`**: find the reason in the `Ready` condition in `kubectl describe machine <name>`, and fix the cause. Do not edit the status by hand.

  | reason | What ONP does on its own | What to check |
  |---|---|---|
  | `BootTimeout`, `PowerOnTimeout` | If the Node becomes Ready late, even because you powered it on by hand, ONP moves the Machine to `Ready`. If the node stays off, the Machine stays in `Failed`, and ONP does not wake it again on its own. | "A node does not wake up" above |
  | `TemplateRejected` | ONP applies the template again every minute, and moves the Machine to `Ready` when the Node accepts it. If the Node goes down, ONP moves the Machine to `Off`. | The `template.labels`, `template.taints`, and `Machine.spec.labels` values named in the Event message |
  | `ShutdownTimeout` | If the Node becomes NotReady after this failure, ONP moves the Machine to `Off`. Otherwise it waits, because the node may be on with only its network cut off. | Whether the shutdown-agent runs on the node, and whether the host is actually on |

  After you fix the cause, wake the node again with `onp.zzzinho.github.io/wake-now`, whatever the reason. If the Node is Ready, ONP adopts it as `Ready`. If not, ONP powers it on. ONP removes its own cordon when the Machine becomes `Ready`, and leaves a cluster operator's cordon in place.

  ```bash
  kubectl annotate machine worker-1 onp.zzzinho.github.io/wake-now=true
  ```

  If you set `onp.zzzinho.github.io/drain-now` on a `Failed` Machine, ONP records a `DrainRefused` Event and removes the annotation.

  A Machine that moved to `Failed` with `BootTimeout` or `PowerOnTimeout` keeps its `maxNodes` slot only for `bootTimeout`. If the node comes up after that, even because you powered it on by hand, it and other Machines woken in the meantime can exceed `maxNodes` together. ONP never powers off a node merely because the pool is over the limit. Check how many nodes in the pool are on before you power on a node by hand or set `wake-now`.
- **You see a `DrainTimeout` Event**: the drain did not finish within `drain.timeoutSeconds`, so ONP did not power off the node and returned the Machine to `Ready`. The messages of the Event and of the `DrainSucceeded` condition list up to three Pods that remained on the node, each with a reason. Pods with no controller or with `onp.zzzinho.github.io/do-not-disrupt` come first, then Pods whose eviction was not granted (check the PodDisruptionBudget), then Pods that are still terminating. For the first two, delete the Pod or use `drain.force`. Automatic scale-down does not choose this node again while a Pod remains.

- **New CRD fields do not appear after an upgrade**: see [Upgrading](#upgrading). If the output of `kubectl explain` is out of date, delete `~/.kube/cache` and check again.

## Limits and scope

ONP does not do the following:

- OS or kubelet installation, PXE, cloud-init, or joining new nodes to the cluster
- Node health checks or self-healing
- Pod scheduling itself (kube-scheduler does this)
- Utilization-based consolidation or bin-packing (there is no `WhenUnderutilized`)
- Multiple clusters

Current limits:

- Wake-on-LAN is the only power-on implementation. The `PowerProvider` interface leaves room for IPMI and Redfish, but neither is implemented. Power-off always goes through the shutdown-agent.
- ONP does not automatically retry a Machine that failed to wake. If its Node does not become Ready late, wake it again with `onp.zzzinho.github.io/wake-now`.
- The record of nodes that a Pod did not land on is separate for each Pod. If Pods that cannot land appear at different times, ONP wakes nodes separately for each of them. This includes the Pods that a CronJob creates.
- ONP picks one node to wake for each pending Pod. If several Pods fit the same nodes, ONP wakes the nodes one after another. It does not wake the next node while a node that fits is booting, or has been Ready for less than 2 minutes.
- WoL is a protocol without a response, so ONP cannot tell why a node did not come up (the packet did not arrive, a BIOS setting, or a boot failure).

## Project status

ONP is still at 0.x, and the API is `v1alpha1`. The CRDs, the Helm values, and the behavior may change in incompatible ways between versions.

- **Tested on real hardware**: versions up to 0.10.0. Wake, Pod scheduling, drain, power-off, automatic scale-down that stops when a Pod arrives, and the move from 0.9.0 were tested on a microk8s cluster with one WoL node.
- **Covered only by automated tests**: `Failed` recovery, the protection of Pods without a controller, less frequent wakes for a Pod that earlier wakes did not help, and the Kubernetes library update in 0.11.0.
- **Not tested yet**: pools that power several nodes on and off together, arm64 nodes, and distributions other than microk8s.

The changes in each version, the test records, and future plans are in [`ROADMAP.md`](ROADMAP.md) (Korean).

## Documentation

- [`docs/DESIGN.en.md`](docs/DESIGN.en.md): design document. Goals, trade-offs, state machine, failure modes
- [`docs/upgrade-from-0.9.en.md`](docs/upgrade-from-0.9.en.md): moving from 0.9.0 or earlier to 0.10
- [`docs/e2e/`](docs/e2e/README.md) (Korean): test scenarios for a real cluster
- [`ROADMAP.md`](ROADMAP.md) (Korean): milestones, changes by version, test records
- [`config/samples/`](config/samples/): example `NodePool` and `Machine`

## Contributing

Issues and PRs are welcome. For a change in behavior, open an issue first to discuss the intent.

```bash
make build      # go build ./... (checks that all packages compile, keeps no binaries)
make test       # unit tests
make vet
make fmt
make generate   # regenerate DeepCopy if you changed the API types
make manifests  # regenerate CRDs and RBAC
```

[`CONTRIBUTING.en.md`](CONTRIBUTING.en.md) covers building and testing, regenerating files, commit conventions (DCO sign-off), and the PR process. Report security vulnerabilities through the process in [`SECURITY.en.md`](SECURITY.en.md).

## License

[Apache License 2.0](LICENSE)
