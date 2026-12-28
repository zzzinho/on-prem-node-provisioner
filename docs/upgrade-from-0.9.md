# 0.9.0 이하에서 0.10 으로 옮기기

[English](upgrade-from-0.9.en.md)

0.10.0 은 API 그룹 이름이 바뀌어 `helm upgrade` 로 올릴 수 없음. 이 문서의 순서대로 옮길 것. 0.10.0 이후의 업그레이드는 [README 의 업그레이드](../README.md#업그레이드)를 따를 것.

## API 그룹 이름

API 그룹과 ONP 의 라벨·어노테이션 접두사가 `onp.io` 에서 `onp.zzzinho.github.io` 로 바뀜. `onp.io` 는 프로젝트가 소유한 도메인이 아님. 새 버전은 옛 이름을 읽지 않고, 기존 Machine·NodePool 은 자동으로 넘어오지 않음. 이 업그레이드에 `helm upgrade` 사용 금지. `helm upgrade` 는 `crds/` 의 새 CRD 를 설치하지 않음.

순서를 반드시 지킬 것. 옛 컨트롤러와 새 컨트롤러는 leader election 의 Lease 이름이 달라 서로를 막지 않음. 새 객체는 옛 ONP 를 지운 뒤에 만들 것. 두 CRD 가 함께 있는 동안에는 `machines` 가 어느 쪽인지 알 수 없으므로 `machines.onp.io` 처럼 그룹까지 적을 것. 아래 예의 네임스페이스와 release 이름은 `onp-system` 과 `onp`. `kubectl`, `jq`, Helm 3.8 이상 필요.

**1. 백업 후 새 매니페스트 만들기.**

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

status 와 어노테이션은 옮기지 않음. `onp.io/pool` 처럼 직접 정한 라벨과 taint 는 ONP 가 읽지 않으므로 그대로 둘 것. 매니페스트를 Git 에 두고 있다면 `apiVersion` 과 `onp.io/managed` 를 고친 새 파일을 준비만 하고, 반영은 5에서 할 것. 새 CRD 가 설치되기 전에 반영하면 적용이 실패함. `onp-values.yaml` 에 `onp.io/` 키가 있으면 새 이름으로 바꾸고, 4의 "바뀐 Helm 값" 목록대로 고칠 것. Argo CD 로 배포했다면 Application 의 Helm 값을 똑같이 고칠 것. 옛 키를 남기면 새 기본값과 합쳐져, 6에서 옛 라벨을 지울 때 ONP 파드가 갈 노드를 잃음.

0.8.6 이하라면 새 CRD 가 거부하는 값이 있을 수 있음. 지금 아래 스크립트로 찾아 `onp-new-*.json` 을 고칠 것. 읽기만 하는 스크립트이고, 새 CRD 를 설치하기 전에 실행할 것.

```bash
curl -fsSLO https://raw.githubusercontent.com/zzzinho/on-prem-node-provisioner/v0.10.0/scripts/check-existing-objects.sh
bash check-existing-objects.sh
```

**2. 옛 ONP 로 모든 노드 켜기.** 먼저 자동 scale-down 을 끌 것.

```bash
kubectl get nodepools.onp.io -o name \
  | xargs -I{} kubectl patch {} --type=merge -p '{"spec":{"disruption":{"consolidateAfter":null}}}'
kubectl annotate machines.onp.io --all onp.io/wake-now=true --overwrite
kubectl get machines.onp.io -w   # 모두 Ready 가 될 때까지
```

0.8.6 이하에서 `Failed` 인 Machine 은 `wake-now` 를 무시함. 그 Machine 과 끝내 켜지지 않는 노드는 기다리지 말고 3으로 넘어갈 것.

켜 두고 옮기면 옛 컨트롤러가 자기 cordon 을 풀고, `nodeRetention: Delete` 풀의 Node 가 다시 등록됨. 꺼진 채 옮기면 새 ONP 는 옛 cordon 표시를 운영자의 cordon 으로 봐서 그 노드를 깨우지 않음. 지워진 Node 의 기록(`status.lastNode`)도 사라져, `kubernetes.io/os` 같은 kubelet 라벨을 고르는 파드로는 깨우지 않음.

**3. 새 키 함께 달기.** 옛 키는 아직 지우지 말 것. 새 ONP 는 새 키만 읽으므로, 빠뜨리면 항상 켜진 노드도 drain 할 수 있음.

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

Deployment 같은 파드 템플릿에도 새 어노테이션을 더할 것. 그러지 않으면 다시 만들어진 파드가 보호를 잃음.

kubelet 의 `--node-labels` 로 `onp.io/managed` 나 `onp.io/always-on` 을 단다면 거기에도 새 라벨을 더할 것. 그러지 않으면 꺼지면서 지워졌다가 다시 등록된 Node 에 새 라벨이 없어, shutdown-agent 가 뜨지 않고 끄기가 실패함.

**4. 옛 ONP 를 지우고 새 버전 설치.** 먼저 `onp-values.yaml` 의 `image` 를 지울 것. 그러면 차트가 공개 이미지 `ghcr.io/zzzinho/<component>:0.10.0` 을 받음. 옛 `image.tag` 를 남기면 옛 이미지를 받음.

[직접 빌드한 이미지](../README.md#이미지-직접-빌드-선택)를 쓴다면 `image` 를 지우지 말고, 새 이미지를 먼저 올린 뒤 `image.tag` 를 그 태그로 바꿀 것. 옛 이미지와 다른 태그를 쓸 것. 같은 태그를 다시 쓰면 이미지를 이미 받아 둔 노드에서 옛 바이너리가 뜨고, 새 객체를 읽지 못함.

```bash
helm uninstall onp -n onp-system --wait
kubectl -n onp-system get pods   # 옛 ONP 파드가 없어야 함

helm install onp oci://ghcr.io/zzzinho/charts/onp --version 0.10.0 \
  -n onp-system --create-namespace -f onp-values.yaml
```

`onp-values.yaml` 은 1에서 저장하고 고친 값. `helm uninstall` 은 옛 CRD 와 객체를 남김.

이 버전에서 바뀐 Helm 값:

- `wolAgent.listenAddr` 는 없어짐. 지정했다면 지우고 `wolAgent.port` 만 쓸 것.
- `namespace.create` 와 `namespace.podSecurityEnforce` 는 없어짐. 네임스페이스는 `--create-namespace` 나 `kubectl create namespace` 로 만들고 PSA 라벨을 직접 달 것. `namespace.create: true` 였다면 `helm uninstall` 이나 Argo CD 의 prune 이 네임스페이스와 그 안의 Secret 까지 지움. 먼저 백업할 것. Argo CD 는 리비전을 바꾸기 전에 자동 sync 를 끄고, 그 Namespace 에 `argocd.argoproj.io/sync-options: Prune=false` 어노테이션을 달 것. 이 어노테이션이 없으면 나중에 prune 을 켤 때 지워짐.
- `controller.leaderElect` 의 기본값이 `true` 로 바뀜. `false` 로 지정했다면 그 줄을 지울 것.
- `placement.tolerations` 의 기본값이 `operator: Exists` 에서 컨트롤 플레인 taint 2개로 바뀜. 항상 켜진 노드에 직접 단 taint 가 있으면 이 값에 더할 것.
- 차트가 모르는 키와 틀린 타입을 거부함(`values.schema.json`). 옛 값 파일에서 없어진 키와 오타를 지울 것.

2에서 켜지 못한 노드에 ONP 의 cordon 이 남아 있으면, 옛 ONP 를 지운 뒤 표시의 이름을 바꿀 것. 새 ONP 가 깨울 때 cordon 을 해제함.

```bash
kubectl get nodes -o json \
  | jq -r '.items[] | select(.metadata.annotations["onp.io/cordoned-by-onp"] != null) | .metadata.name' \
  | while read -r node; do
      kubectl annotate node "$node" onp.zzzinho.github.io/cordoned-by-onp=true onp.io/cordoned-by-onp-
    done
```

`nodeRetention: Delete` 풀에서 켜지 못한 노드는 Node 가 없음. 필요하면 새 Machine 에 `onp.zzzinho.github.io/wake-now=true` 를 달아 한 번 깨울 것.

**5. 새 객체 만들기.** NodePool 을 먼저 만들 것. 풀의 template 은 Machine 이 `Ready` 가 될 때 Node 에 붙음. Git 에 둔 매니페스트도 이때 반영할 것. `consolidateAfter` 가 2에서 지우기 전의 값인지 확인할 것. 비어 있으면 자동 scale-down 이 돌지 않음.

```bash
kubectl apply --dry-run=server -f onp-new-nodepools.json -f onp-new-machines.json
kubectl apply -f onp-new-nodepools.json
kubectl apply -f onp-new-machines.json
kubectl get machines.onp.zzzinho.github.io
```

Node 가 Ready 면 새 Machine 은 전원 명령 없이 `Ready` 가 됨. Ready 가 아니면 `Off` 로 시작함.

**6. 확인한 뒤 옛 것 지우기.** 옛 CRD 를 지우면 옛 Machine·NodePool 도 모두 지워짐. 워크로드의 `nodeSelector`·affinity 에 `onp.io/managed`, `onp.io/always-on` 이 있으면 새 이름으로 먼저 바꿀 것. 그러지 않으면 그 파드가 Pending 으로 남음. kubelet 의 `--node-labels` 에서도 옛 라벨을 뺄 것.

```bash
kubectl label node --all onp.io/always-on- onp.io/managed-
kubectl annotate node --all onp.io/do-not-disrupt- onp.io/cordoned-by-onp-
kubectl annotate pods -A --all onp.io/do-not-disrupt-
kubectl delete crd machines.onp.io nodepools.onp.io
kubectl -n onp-system delete lease onp-controller.onp.io --ignore-not-found
```

파드 템플릿의 옛 어노테이션도 지울 것.

**Argo CD 로 배포했다면** 4의 `helm` 명령 대신 Application 을 새 차트로 바꿔 sync 할 것. 공개 차트 `ghcr.io/zzzinho/charts/onp` 의 `0.10.0` 이나 이 저장소의 `v0.10.0` 태그를 가리키게 하고, `image` 값도 4처럼 고칠 것. NodePool 이 Git 에 있으면 2의 변경은 Git 의 옛 객체에서 할 것. 새 Machine·NodePool 은 이 sync 에 넣지 말고, 옛 ONP 파드가 모두 사라진 뒤 5에서 더할 것. 옛 CRD 는 0.8.2 부터 `Prune=false` 라 남음. 그 전 버전에서는 prune 이 옛 CRD 와 객체를 지울 수 있으니 prune 을 끄고 sync 할 것. 옛 객체를 다른 Application 이 관리하면 prune 될 수 있으니 1의 백업을 먼저 할 것.

## drain 이 내리는 파드

- 자동 scale-down 은 파드를 evict 하지 않음. 0.9.0 까지는 빈 노드를 고른 뒤 cordon 이 자리 잡기 전에 붙은 파드를 evict 하고 노드를 껐음. 이제는 `ScaleDownAborted` Event 를 남기고 `Ready` 로 돌아감.
- `drain.force` 가 아니면 수동 drain 도 컨트롤러가 없는 파드를 evict 하지 않음. 그런 파드가 있는 노드는 꺼지지 않고 drain timeout 뒤 `Ready` 로 돌아감. 전처럼 끄려면 그 파드를 먼저 지우거나 `drain.force: true` 로 둘 것.
