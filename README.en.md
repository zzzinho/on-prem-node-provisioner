# ONP — On-Prem Node Provisioner

[한국어](README.md)

[![CI](https://github.com/zzzinho/on-prem-node-provisioner/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/zzzinho/on-prem-node-provisioner/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.27-00ADD8.svg)](go.mod)
[![API](https://img.shields.io/badge/API-onp.zzzinho.github.io%2Fv1alpha1-orange.svg)](api/v1alpha1)

A Kubernetes controller that powers on physical nodes with Wake-on-LAN when you need them, and powers them off when they are empty.

- **Power on**: picks a node that can run the Pod that could not be scheduled, and wakes it.
- **Power off**: powers off only nodes without Pods, and stops if a Pod arrives in the meantime.
- **Configure**: declare the policy in a `NodePool` and each physical node in a `Machine`.

ONP controls only the power of nodes that have already joined the cluster. It does not install an OS, join nodes, or schedule Pods.

## How it works

```mermaid
flowchart LR
  pod["Pending Pod"] --> ctrl
  subgraph on["Always-on node"]
    ctrl["onp-controller"] -->|"wake request"| wol["onp-wol-agent"]
  end
  subgraph node["Managed node"]
    sd["onp-shutdown-agent"]
  end
  wol -->|"magic packet"| node
  ctrl -->|"Machine.status"| sd
  sd -->|"systemctl poweroff"| node
```

## Requirements

- Kubernetes 1.25 or later, Helm 3.8 or later
- At least one node that is always on, usually a control plane node. It must be on the same L2 network as the nodes to wake, with TCP port 9119 free.
- Nodes to wake: joined to the cluster, running systemd, with WoL enabled in the BIOS and on the NIC
- Privileged Pods allowed, for the shutdown-agent

## Quick start

> [!WARNING]
> After you create a `Machine`, ONP can power off its node even if the node was already on. If WoL does not work, a person has to power the node on again, so [check WoL](docs/operations.en.md#checking-wol) first.

**1. Label the nodes**

```bash
# A node that must stay on. Add the label to every control plane node
kubectl label node <always-on-node> onp.zzzinho.github.io/always-on=true
# A node that ONP powers on and off
kubectl label node worker-1 onp.zzzinho.github.io/managed=true
```

**2. Install**

```bash
kubectl create namespace onp-system
kubectl label ns onp-system pod-security.kubernetes.io/enforce=privileged
helm install onp oci://ghcr.io/zzzinho/charts/onp --version 0.11.0 -n onp-system
kubectl -n onp-system get pods -o wide   # all Running, with a shutdown-agent on worker-1
```

**3. Create a NodePool and a Machine**

Save this as `onp.yaml` and run `kubectl apply -f onp.yaml`.

```yaml
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: NodePool
metadata:
  name: edge
spec:
  maxNodes: 5                    # how many nodes can be on at the same time
  machineSelector:
    matchLabels: { onp.zzzinho.github.io/pool: edge }
  template:
    labels: { onp.zzzinho.github.io/pool: edge }  # labels to add to the Node after it wakes
  disruption:
    consolidationPolicy: WhenEmpty
    # consolidateAfter: 5m       # power off a node that is empty for this long. Turn it on in step 5
---
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: Machine
metadata:
  name: worker-1
  labels: { onp.zzzinho.github.io/pool: edge }  # must match machineSelector of the pool
spec:
  nodeName: worker-1
  capacity: { cpu: "8", memory: 31Gi }  # from kubectl get node worker-1 -o jsonpath='{.status.allocatable}'
  power:
    provider: wol
    wol:
      macAddress: "aa:bb:cc:dd:ee:ff"
```

**4. Power the node off and on**

This command evicts the Pods on worker-1 and powers it off. The `emptyDir` data of those Pods is lost.

```bash
kubectl annotate machine worker-1 onp.zzzinho.github.io/drain-now=true
kubectl get machines -w          # Ready → Draining → ShuttingDown → Off
```

Create a Pod that needs this node, and the node comes back on.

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

**5. Power off automatically**

After you see the node come back, uncomment `consolidateAfter` and apply the file again. Delete `demo`, and the node powers off a little later.

```bash
kubectl apply -f onp.yaml
kubectl delete deployment demo
```

## Common commands

| To do this | Run |
|---|---|
| Power on now | `kubectl annotate machine <name> onp.zzzinho.github.io/wake-now=true` |
| Power off now | `kubectl annotate machine <name> onp.zzzinho.github.io/drain-now=true` |
| Keep a node from being powered off automatically | `kubectl annotate node <name> onp.zzzinho.github.io/do-not-disrupt=true` |
| See why a node does not power on or off | `kubectl describe machine <name>`, `kubectl describe pod <name>` |

For configuration, upgrades, removal, metrics, and troubleshooting, see [Operating ONP](docs/operations.en.md).

## Project status

ONP is still at 0.x, so versions may contain incompatible changes.

- **Tested on real hardware**: 0.10.0, on a microk8s cluster with one WoL node.
- **Not tested yet**: pools that power several nodes on and off together, arm64 nodes, and other distributions.
- Wake-on-LAN is the only way to power on a node. IPMI and Redfish are planned.

## Documentation

- [Moving from 0.9.0 or earlier](docs/upgrade-from-0.9.en.md)
- [Design document](docs/DESIGN.en.md), [Roadmap](ROADMAP.md) (Korean)
- [Contributing](CONTRIBUTING.en.md), [Reporting a vulnerability](SECURITY.en.md)

## License

[Apache License 2.0](LICENSE)
