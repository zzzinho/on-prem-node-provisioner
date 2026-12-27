# Security policy

[한국어](SECURITY.md)

## Supported versions

Security fixes go only to the latest release (the highest `v*` tag) and the `main` branch. We do not backport fixes to earlier versions. Upgrade to the latest version.

The API is `v1alpha1` and is not stable yet.

## Reporting a vulnerability

**Do not report a vulnerability in a public issue or PR.** Use GitHub's private vulnerability reporting.

1. Open the **Security** tab of the repository.
2. Click **Report a vulnerability**.
3. Describe the affected versions and components, the steps to reproduce, and the impact you expect.

Only the maintainers can see your report, and the discussion continues inside that report (a draft security advisory). When a fix is available, we publish the same advisory. We do not promise a response time.

## Security-sensitive parts

ONP controls the power of physical nodes, so a compromise of the components below has a large impact. For the design background, see [`docs/DESIGN.en.md`](docs/DESIGN.en.md).

### onp-shutdown-agent (privileged DaemonSet)

- It runs with `privileged: true` and `hostPID: true`. It uses `nsenter` to enter the namespaces of the host's PID 1 and runs `systemctl poweroff`. Taking over this Pod is equivalent to taking over the host of that node.
- It is placed only on nodes with the `onp.zzzinho.github.io/managed=true` label, which are the nodes that ONP powers off. It must not run on always-on nodes.
- Its only Kubernetes API permissions are `get`/`list`/`watch` on Machines and `create`/`patch` on Events. It does not write Machine status, and it powers off the host only when its own node's Machine becomes `ShuttingDown`.
- The installation namespace must allow Pod Security Admission `privileged`. Do not run other workloads in this namespace.

### onp-wol-agent (hostNetwork DaemonSet) and the bearer token

- It runs with `hostNetwork: true` because a Wake-on-LAN magic packet is an L2 broadcast. For this reason, a NetworkPolicy cannot block the `/wake` endpoint.
- A bearer token shared with the controller protects `/wake` (`wolAgent.auth.enabled`, on by default). If you turn the token off, any Pod in the cluster and any host that can reach this port can wake any MAC address. Do not turn it off.
- The token does not cover everything. Wake-on-LAN itself has no authentication, so a host on the same L2 segment can send a magic packet directly, without the wol-agent. `/wake` is also plain HTTP, so anyone who can see the traffic between the controller and the agent can read the token.
- When the chart manages the Secret, it generates a random token at installation and reuses it on upgrade. Renderers that cannot query the cluster, such as `helm template` and Argo CD, generate a new token on every render, so set `wolAgent.auth.existingSecret` to a Secret that you created yourself.
- Anyone who can read the Secret that holds the token can wake nodes. Keep read access to Secrets in the installation namespace narrow.
- The wol-agent has no Kubernetes API permissions. No Role is bound to its ServiceAccount, and it does not mount a token (`automountServiceAccountToken: false`).

### onp-controller RBAC

- With cluster-wide permissions, the controller can `patch` Nodes (cordon, labels, taints), `delete` Nodes (`nodeRetention: Delete`), and evict Pods through `pods/eviction`. It does not delete Pods directly, and it respects PDBs.
- The full rules are in [`config/rbac/role.yaml`](config/rbac/role.yaml) and the chart's [`clusterrole.yaml`](charts/onp/templates/clusterrole.yaml). Anyone who takes over the controller's ServiceAccount can drain nodes and power them off, so do not share the ServiceAccount with other workloads.
- A user who can create Pods can wake nodes with a Pod that cannot be scheduled. Set `maxNodes` to limit this (the default is no limit).
- Write access to `NodePool` and `Machine` is control over node power. Grant RBAC for these CRDs only to cluster operators.
