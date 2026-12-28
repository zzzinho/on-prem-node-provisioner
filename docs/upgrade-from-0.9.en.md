# Moving from 0.9.0 or earlier to 0.10

[한국어](upgrade-from-0.9.md)

0.10.0 renames the API group, so `helm upgrade` cannot take you there. Follow the order in this document. For upgrades after 0.10.0, see [Upgrading in the README](../README.en.md#upgrading).

## The API group name

The API group and the prefix of ONP's labels and annotations changed from `onp.io` to `onp.zzzinho.github.io`. The project does not own the `onp.io` domain. The new version does not read the old names, and existing Machines and NodePools do not move over by themselves. Do not use `helm upgrade` for this upgrade. `helm upgrade` does not install the new CRDs in `crds/`.

Keep the order. The old and new controllers use different Lease names for leader election, so they do not block each other. Create the new objects only after you remove the old ONP. While both CRDs exist, `machines` is ambiguous, so write the group too, as in `machines.onp.io`. The examples use the namespace `onp-system` and the release name `onp`. You need `kubectl`, `jq`, and Helm 3.8 or later.

**1. Back up and generate the new manifests.**

```bash
kubectl get nodepools.onp.io -o yaml > onp-old-nodepools.yaml
kubectl get machines.onp.io -o yaml > onp-old-machines.yaml
helm get values onp -n onp-system -o yaml > onp-values.yaml

for kind in nodepools machines; do
  kubectl get "$kind.onp.io" -o json | jq '{apiVersion: "v1", kind: "List", items: [.items[]
    | {apiVersion: "onp.zzzinho.github.io/v1alpha1", kind,
       metadata: ({name: .metadata.name, labels: .metadata.labels} | with_entries(select(.value != null))),
       spec}]}' \
    | sed 's#"onp\.io/managed"#"onp.zzzinho.github.io/managed"#g' > "onp-new-$kind.json"
done
```

Status and annotations do not move. ONP does not read labels and taints that you chose, such as `onp.io/pool`, so keep them. If you keep the manifests in Git, only prepare new files with `apiVersion` and `onp.io/managed` changed, and roll them out in step 5. Before the new CRDs are installed, applying them fails. If `onp-values.yaml` has `onp.io/` keys, change them to the new name, and apply the list "Helm values that changed" in step 4. If you deploy with Argo CD, make the same changes to the Helm values of the Application. If you keep an old key, Helm merges it with the new default, and the ONP Pods have no node to run on when you remove the old labels in step 6.

With 0.8.6 or earlier, you may have values that the new CRDs reject. Find them now with the script below and fix `onp-new-*.json`. The script only reads. Run it before you install the new CRDs.

```bash
curl -fsSLO https://raw.githubusercontent.com/zzzinho/on-prem-node-provisioner/v0.10.0/scripts/check-existing-objects.sh
bash check-existing-objects.sh
```

**2. Wake every node with the old ONP.** Turn off automatic scale-down first.

```bash
kubectl get nodepools.onp.io -o name \
  | xargs -I{} kubectl patch {} --type=merge -p '{"spec":{"disruption":{"consolidateAfter":null}}}'
kubectl annotate machines.onp.io --all onp.io/wake-now=true --overwrite
kubectl get machines.onp.io -w   # until all are Ready
```

In 0.8.6 or earlier, a `Failed` Machine ignores `wake-now`. Do not wait for such a Machine, or for a node that never comes up. Go on to step 3.

With the nodes on, the old controller lifts its own cordons, and the Nodes of `nodeRetention: Delete` pools register again. If you move while a node is off, the new ONP reads the old cordon marker as an operator's cordon and does not wake that node. The record of a deleted Node (`status.lastNode`) is lost too, so a Pod that selects a kubelet label such as `kubernetes.io/os` does not wake it.

**3. Add the new keys next to the old ones.** Do not remove the old keys yet. The new ONP reads only the new keys, so if you miss one, it can drain an always-on node.

```bash
kubectl label node -l onp.io/always-on=true onp.zzzinho.github.io/always-on=true
kubectl label node -l onp.io/managed=true onp.zzzinho.github.io/managed=true

kubectl get nodes -o json \
  | jq -r '.items[] | select(.metadata.annotations["onp.io/do-not-disrupt"] == "true") | .metadata.name' \
  | while read -r node; do kubectl annotate node "$node" onp.zzzinho.github.io/do-not-disrupt=true; done

kubectl get pods -A -o json \
  | jq -r '.items[] | select(.metadata.annotations["onp.io/do-not-disrupt"] == "true") | "\(.metadata.namespace) \(.metadata.name)"' \
  | while read -r ns pod; do kubectl annotate pod -n "$ns" "$pod" onp.zzzinho.github.io/do-not-disrupt=true; done
```

Add the new annotation to Pod templates, such as those of Deployments, too. Otherwise a recreated Pod loses the protection.

If the kubelet's `--node-labels` sets `onp.io/managed` or `onp.io/always-on`, add the new label there too. Otherwise a Node that ONP deletes at power-off registers again without the new label, no shutdown-agent runs on it, and the next power-off fails.

**4. Remove the old ONP and install the new version.** First remove `image` from `onp-values.yaml`. The chart then pulls the public images `ghcr.io/zzzinho/<component>:0.10.0`. If you keep the old `image.tag`, the chart pulls the old images.

If you use [images that you build yourself](../README.en.md#build-the-images-yourself-optional), keep `image`. Push the new images first, and change `image.tag` to their tag. Use a tag that the old images do not have. If you reuse a tag, a node that already has the image runs the old binary, which cannot read the new objects.

```bash
helm uninstall onp -n onp-system --wait
kubectl -n onp-system get pods   # no old ONP Pods

helm install onp oci://ghcr.io/zzzinho/charts/onp --version 0.10.0 \
  -n onp-system --create-namespace -f onp-values.yaml
```

`onp-values.yaml` has the values that you saved in step 1 and edited. `helm uninstall` keeps the old CRDs and objects.

Helm values that changed in this version:

- `wolAgent.listenAddr` is gone. If you set it, remove it and use only `wolAgent.port`.
- `namespace.create` and `namespace.podSecurityEnforce` are gone. Create the namespace with `--create-namespace` or `kubectl create namespace`, and add the PSA label yourself. If you used `namespace.create: true`, `helm uninstall` or an Argo CD prune also deletes the namespace and the Secrets in it. Back them up first. In Argo CD, turn off automatic sync before you change the revision, and add the annotation `argocd.argoproj.io/sync-options: Prune=false` to that Namespace. Without the annotation, Argo CD deletes the namespace when you turn prune on later.
- The default of `controller.leaderElect` changed to `true`. If you set it to `false`, delete that line.
- The default of `placement.tolerations` changed from `operator: Exists` to the two control plane taints. If your always-on nodes have taints of your own, add them to this value.
- The chart now rejects unknown keys and wrong types (`values.schema.json`). Remove the keys that are gone, and any typos, from your old values files.

If a node that you could not wake in step 2 still has ONP's cordon, rename the marker after you remove the old ONP. The new ONP lifts the cordon when it wakes the node.

```bash
kubectl get nodes -o json \
  | jq -r '.items[] | select(.metadata.annotations["onp.io/cordoned-by-onp"] != null) | .metadata.name' \
  | while read -r node; do
      kubectl annotate node "$node" onp.zzzinho.github.io/cordoned-by-onp=true onp.io/cordoned-by-onp-
    done
```

A node that you could not wake in a `nodeRetention: Delete` pool has no Node. If you need it, wake it once by setting `onp.zzzinho.github.io/wake-now=true` on the new Machine.

**5. Create the new objects.** Create the NodePools first. ONP applies the pool template to the Node when the Machine becomes `Ready`. Roll out the manifests that you keep in Git now too. Check that `consolidateAfter` has the value from before step 2. Without a value, automatic scale-down does not run.

```bash
kubectl apply --dry-run=server -f onp-new-nodepools.json -f onp-new-machines.json
kubectl apply -f onp-new-nodepools.json
kubectl apply -f onp-new-machines.json
kubectl get machines.onp.zzzinho.github.io
```

If the Node is Ready, the new Machine becomes `Ready` without a power command. Otherwise it starts as `Off`.

**6. Check the result, then remove the old things.** Deleting the old CRDs also deletes every old Machine and NodePool. If the `nodeSelector` or affinity of a workload uses `onp.io/managed` or `onp.io/always-on`, change it to the new name first. Otherwise those Pods stay Pending. Remove the old labels from the kubelet's `--node-labels` too.

```bash
kubectl label node --all onp.io/always-on- onp.io/managed-
kubectl annotate node --all onp.io/do-not-disrupt- onp.io/cordoned-by-onp-
kubectl annotate pods -A --all onp.io/do-not-disrupt-
kubectl delete crd machines.onp.io nodepools.onp.io
kubectl -n onp-system delete lease onp-controller.onp.io --ignore-not-found
```

Remove the old annotation from Pod templates too.

**If you deploy with Argo CD**, switch the Application to the new chart and sync it, instead of the `helm` commands in step 4. Point it to version `0.10.0` of the public chart `ghcr.io/zzzinho/charts/onp`, or to the tag `v0.10.0` of this repository, and edit the `image` values as in step 4. If your NodePools are in Git, make the change of step 2 on the old objects in Git. Leave the new Machines and NodePools out of this sync, and add them in step 5 after all old ONP Pods are gone. The old CRDs have `Prune=false` from 0.8.2 on, so they stay. In earlier versions a prune can delete the old CRDs and objects, so sync with prune off. If another Application manages the old objects, it may prune them, so take the backup of step 1 first.

## Pods that a drain evicts

- Automatic scale-down does not evict Pods. Up to 0.9.0, ONP evicted a Pod that arrived after ONP chose an empty node and before the cordon took effect, and then powered off the node. Now ONP records a `ScaleDownAborted` Event and returns the Machine to `Ready`.
- Unless `drain.force` is set, a manual drain does not evict Pods without a controller either. A node with such a Pod stays on, and the Machine returns to `Ready` after the drain timeout. To power off the node as before, delete the Pod first or set `drain.force: true`.
