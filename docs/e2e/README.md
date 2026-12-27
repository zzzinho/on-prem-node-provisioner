# ONP 목적 기능 E2E 재현 가이드

ONP 의 핵심 기능 — pending 파드 spec 으로 적합한 노드를 Wake-on-LAN 으로 깨우고(workload-aware scale-up), 노드가 비면 안전하게 drain 후 전원을 끄는(safe scale-down) — 을 기능별로 실클러스터에서 재현·확인한다. 배포·HA·관측·정책 knob 같은 운영 기능은 여기서 다루지 않는다.

> 노드 이름(`cp-1`, `worker-1`), 풀 이름(`demo`), MAC 주소는 모두 예시다 — 자신의 클러스터 값으로 바꿔 쓴다.

## 전제 (공통)

**Kubernetes 클러스터는 이미 구성돼 있다고 가정한다** — 노드 join 완료, `kubectl` 접근 가능. 추가로 아래 두 종류의 노드가 필요하다.

### 토폴로지

- **항상 켜진 노드**(예: 컨트롤 플레인) — `onp-wol-agent` 가 여기 떠서 같은 L2 세그먼트로 WoL 매직 패킷을 보낸다. 이 문서에서는 `cp-1` 로 부른다.
- **관리 대상 노드**(ONP 가 켜고 끄는 물리 노드, WoL 지원) — 1대 이상. 이 문서에서는 `worker-1` 로 부른다.

### 노드 라벨

```bash
kubectl label node cp-1     onp.zzzinho.github.io/always-on=true --overwrite   # wol-agent 스케줄
kubectl label node worker-1 onp.zzzinho.github.io/managed=true   --overwrite   # shutdown-agent 스케줄
```

> `nodeRetention: Delete` 풀로 검증한다면 Node 에 손으로 단 라벨(`onp.zzzinho.github.io/managed`, `onp.zzzinho.github.io/pool`)은 ONP 가 노드를 끌 때 Node 와 함께 지워진다. 두 라벨을 NodePool `template.labels`(또는 Machine `spec.labels`)에도 적어 두면 ONP 가 다시 깨운 노드가 Ready 가 될 때 붙인다. `onp.zzzinho.github.io/managed` 가 빠지면 shutdown-agent 가 뜨지 않아 다음 scale-down 이 shutdown timeout 으로 `Failed` 가 된다.

> `onp.zzzinho.github.io/pool=demo` 라벨은 손으로 달지 않아도 된다. ONP 는 Machine 이 Ready 가 될 때(이미 켜진 노드를 편입할 때도) `NodePool.template.labels` 를 Node 에 붙인다. 그래서 NodePool 을 Machine 보다 먼저 만든다. Machine 이 Ready 가 된 뒤에 NodePool 을 만들었거나 template 을 바꿨으면 다음에 깨울 때 붙는다. 그 전에 필요하면 `kubectl label node worker-1 onp.zzzinho.github.io/pool=demo` 로 단다.

### ONP 배포 + CRD

```bash
helm show crds oci://ghcr.io/zzzinho/charts/onp --version <version> | kubectl apply -f -
helm upgrade --install onp oci://ghcr.io/zzzinho/charts/onp --version <version> -n onp-system --create-namespace
kubectl -n onp-system rollout status deploy/onp-controller
```

> 릴리스하지 않은 커밋을 검증한다면 [이미지를 직접 빌드](../../README.md#이미지-직접-빌드-선택)하고, `oci://…` 대신 `./charts/onp` 를 쓴다. 이때 `--version` 은 빼고 `--set image.registry=<registry> --set image.repository=<path>` 를 준다.
>
> **함정**: Helm 은 `helm upgrade` 시 `crds/` 의 CRD 를 갱신하지 않는다(최초 install 만). 그래서 CRD 를 차트보다 먼저 적용한다. 안 그러면 새 컨트롤러가 쓰는 status 필드가 저장되지 않는다(`unknown field`).

### Argo CD 로 배포한 클러스터

ONP 를 Argo CD Application(아래 예시는 이름 `onp`, 네임스페이스 `argocd`, automated prune·selfHeal)으로 배포했다면 위 Helm 명령을 쓰지 않는다. **`helm upgrade`·`helm uninstall` 금지** — Argo CD 가 관리하는 리소스를 Argo CD 밖에서 바꾸거나 지우게 된다. CRD(`crds/`)도 Argo CD 가 sync 하므로 `kubectl apply -f charts/onp/crds/` 도 필요 없다. CRD 에는 `argocd.argoproj.io/sync-options: Prune=false` 가 붙어 있어, CRD 파일이 없는 리비전으로 바꿔도 CRD 가(그래서 Machine·NodePool 이) prune 되지 않는다.

Application 은 차트를 Git 리비전으로 고정하고 `wolAgent.auth.existingSecret` 을 지정한다(Argo CD 는 `lookup` 을 못 해 렌더할 때마다 새 토큰을 만든다). 아래 `<Application 매니페스트>` 는 그 Application 을 정의한 파일이다.

**wol-agent 토큰** — Secret 은 `wolAgent.auth.existingSecret` 으로 지정한 것(키 `token`, 예: `onp-wol-auth`)이다. 값을 바꾸면 controller 와 wol-agent 를 함께 재시작한다. 차트에 checksum 어노테이션이 없어 Secret 이 바뀌어도 파드가 스스로 재시작하지 않는다. 노드를 깨우지 않고 토큰이 맞는지 확인하려면 `/wake` 에 **GET** 을 보낸다. 인증을 먼저 검사하므로 불일치면 `401`, 통과면 메서드 검사에서 `405` 로 끝나고 패킷은 나가지 않는다. **POST 는 쓰지 않는다** — 실제 wake 가 될 수 있다.

```bash
IP=$(kubectl get svc onp-wol-agent -n onp-system -o jsonpath='{.spec.clusterIP}')
kubectl get secret onp-wol-auth -n onp-system -o jsonpath='{.data.token}' | base64 -d \
  | sed 's/^/Authorization: Bearer /' \
  | curl -s -o /dev/null -w '%{http_code}\n' -H @- http://$IP:9119/wake   # 401 불일치, 405 통과
```

버전 올리기와 시험 절차는 `onp` Application 을 다른 Application(상위 앱, app-of-apps)이 관리하는지에 따라 다르다. 상위 앱이 Git 에서 `<Application 매니페스트>` 를 sync 하면 [상위 앱이 Application 을 관리할 때](#상위-앱이-application-을-관리할-때)를 따른다. `<Application 매니페스트>` 를 `kubectl apply` 로 직접 적용했으면 [Application 이 단독일 때](#application-이-단독일-때)를 따른다.

어느 경우든 리비전을 올리기 전에 그 리비전의 이미지 3개를 먼저 push 한다. 반영됐는지는 아래 명령으로 확인한다.

```bash
kubectl get application onp -n argocd \
  -o jsonpath='{.status.sync.status} {.status.health.status} {.status.sync.revisions[0]}'   # Synced Healthy <SHA>
```

#### 상위 앱이 Application 을 관리할 때

아래 `<상위 앱>` 은 `onp` Application 을 automated prune·selfHeal 로 관리하는 상위 Application 의 이름이고, `<상위 앱 매니페스트>` 는 그 상위 앱을 정의한 파일이다.

**버전 올리기** — `<Application 매니페스트>` 의 `targetRevision` 을 새 리비전(SHA)으로 바꾸는 PR 을 머지한다. 상위 앱이 `onp` Application 의 spec 을 바꾸고, `onp` 가 새 리비전으로 자동 sync 한다. 머지 뒤 `kubectl apply` 는 하지 않는다.

머지가 곧바로 클러스터에 반영되지는 않는다. Argo CD 는 Git 저장소를 기본 3분 간격(120초에 최대 60초 jitter)으로 폴링해 변경을 찾으므로, 머지 뒤 상위 앱이 변경을 알아채기까지 최대 약 3분을 기다릴 수 있다. 이 값은 `argocd-cm` 의 `timeout.reconciliation`·`timeout.reconciliation.jitter` 로 바뀐다. webhook 을 설정하면 이 폴링을 기다리는 지연을 줄일 수 있다. 다만 webhook 은 실패할 수 있어서 공식 문서는 폴링을 끄지 말라고 권한다. 이 문서의 구조는 상위 앱이 변경을 감지해 `onp` Application 의 spec 을 바꾸고, 그다음 `onp` 가 새 리비전으로 sync 하는 두 단계라서 폴링 주기 하나보다 길어질 수 있다. 2026-12-13 검증 클러스터에서 한 번 잰 값은 머지부터 새 리비전 반영까지 약 5분 30초였다. 이것은 관측이며, 두 번째 단계에 걸리는 시간은 아래 공식 문서에 나와 있지 않아 이 값의 원인은 확인하지 못했다. 기다리는 동안은 위 `kubectl get application` 으로 `<SHA>` 가 바뀌었는지 본다. 참고: [Argo CD FAQ](https://argo-cd.readthedocs.io/en/stable/faq/), [Webhook](https://argo-cd.readthedocs.io/en/stable/operator-manual/webhook/), [Automated Sync](https://argo-cd.readthedocs.io/en/stable/user-guide/auto_sync/).

**머지 전 리비전 올려 보기** — ONP 에 머지하기 전의 커밋을 시험할 때도 그 SHA 로 `targetRevision` 을 바꾸는 PR 을 머지한다. `onp` Application 을 `kubectl patch` 로 직접 바꾸면 상위 앱의 selfHeal 이 매니페스트 값으로 되돌린다.

상위 앱의 `ignoreDifferences` 로 `onp` 의 `targetRevision` 을 무시하게 해 `kubectl patch` 로 바꾼 리비전을 남기는 방법은 쓰지 않는다. 상위 앱의 자동 동기화는 상위 앱이 OutOfSync 일 때만 돈다. 그 값을 무시하면 `targetRevision` 만 바꾼 머지가 상위 앱을 OutOfSync 로 만들지 않아 배포되지 않는다.

**손으로 값을 바꾸는 시험** — 머지로 시험할 수 없을 때만 한다.

> 이 절차는 아직 실클러스터에서 실행해 보지 않았다.
>
> 상위 앱의 자동 동기화가 꺼진 동안에는 그 상위 앱이 관리하는 다른 Application 매니페스트의 변경도 반영되지 않는다. 원복을 잊으면 상위 앱은 멈춘 채 남는다.

1. 상위 앱의 자동 동기화를 끈다.

   ```bash
   kubectl patch application <상위 앱> -n argocd --type merge -p '{"spec":{"syncPolicy":{"automated":null}}}'
   ```

2. `onp` Application 을 바꾼다. 리비전을 바꾸는 명령과 `onp` 의 자동 동기화를 끄는 명령은 [Application 이 단독일 때](#application-이-단독일-때)의 `kubectl patch` 와 같다.
3. 끝나면 `<상위 앱 매니페스트>` 를 다시 적용해 상위 앱의 자동 동기화를 되돌린다. 상위 앱이 `onp` Application 의 `targetRevision`·`automated` 를 매니페스트 값으로 되돌린다. 상위 앱과 `onp` 의 `SYNC STATUS` 가 모두 `Synced` 인지 확인한다.

   ```bash
   kubectl apply -f <상위 앱 매니페스트>
   kubectl get application -n argocd
   ```

#### Application 이 단독일 때

상위 앱 없이 `<Application 매니페스트>` 를 `kubectl apply` 로 직접 적용한 경우다. 매니페스트를 머지만 해서는 반영되지 않는다.

**버전 올리기** — `<Application 매니페스트>` 의 `targetRevision` 을 새 리비전으로 바꿔 머지하고 적용한다.

```bash
kubectl apply -f <Application 매니페스트>
```

**머지 전 리비전 올려 보기** — Application 의 리비전만 바꾸면 자동 동기화가 그 리비전을 반영한다.

```bash
kubectl patch application onp -n argocd --type json \
  -p '[{"op":"replace","path":"/spec/sources/0/targetRevision","value":"<브랜치 또는 SHA>"}]'
```

**손으로 값을 바꾸는 시험** — selfHeal 이 되돌리지 않게 자동 동기화를 끈다.

```bash
kubectl patch application onp -n argocd --type merge -p '{"spec":{"syncPolicy":{"automated":null}}}'
```

**끝(원복)** — `<Application 매니페스트>` 를 다시 적용하면 `targetRevision`·`automated` 가 파일 값으로 돌아온다. `Synced` 를 확인한다.

```bash
kubectl apply -f <Application 매니페스트>
```

### NodePool + Machine

풀 정책 1개와, 관리 노드마다 Machine 1개를 만든다(아래는 예시 — 노드 이름·MAC·용량을 자신의 값으로 바꾼다):

```yaml
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: NodePool
metadata: { name: demo }
spec:
  minNodes: 0
  maxNodes: 3
  machineSelector: { matchLabels: { onp.zzzinho.github.io/pool: demo } }
  template:        { labels:      { onp.zzzinho.github.io/pool: demo } }
---
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: Machine
metadata:
  name: worker-1
  labels: { onp.zzzinho.github.io/pool: demo }          # 풀 멤버십
spec:
  nodeName: worker-1
  capacity: { cpu: "4", memory: 8Gi }    # 꺼진 상태 fit-check 용 (Node 의 allocatable 에 맞춤)
  labels:   { kubernetes.io/hostname: worker-1 }
  power:    { provider: wol, wol: { macAddress: "aa:bb:cc:dd:ee:ff", broadcastAddress: "255.255.255.255" } }
  shutdown: { provider: agent }
```

`config/samples/` 의 예시 매니페스트를 복사해 써도 된다.

### 관찰 명령 (모든 문서 공통)

```bash
kubectl get machine worker-1 -w                                                   # 상태 머신 실시간
kubectl get events --field-selector involvedObject.name=worker-1 --sort-by=.lastTimestamp
kubectl get nodes
kubectl -n onp-system port-forward deploy/onp-controller 8080:8080 &              # 메트릭
curl -s localhost:8080/metrics | grep '^onp_'
```

### 관리 노드 비우기 (scale-down 계열 전제: 02 / 03 / 04)

ONP 의 자동 scale-down 은 노드가 **빈 상태**(workload 파드 없음 — DaemonSet·mirror 파드는 제외)일 때만 동작한다. 따라서 02/03/04 를 재현하려면 관리 노드를 먼저 비운다. 테스트 클러스터라면 관리 노드에 워크로드를 두지 않는 게 가장 간단하다. 이미 떠 있다면 무엇이 도는지 확인하고 다른 노드로 옮기거나 0 으로 스케일 다운한다:

```bash
kubectl get pods -A --field-selector spec.nodeName=worker-1   # workload 파드 확인 (DaemonSet 제외)
# 각 워크로드를 graceful 하게 내린다: Deployment/StatefulSet replicas=0, Operator 는 자체 방식.
```

> do-not-disrupt 파드도 workload 로 카운트되므로(03 참고), 비울 때 누락하면 노드가 "비었다"고 판정되지 않는다. 복원은 내렸던 워크로드를 되돌리면 된다 — 노드를 수동 cordon 했다면 재기상 후 uncordon 한다.

## 목적 기능 테스트

워크로드-aware wake(01) 와 안전한 scale-down(02) 이 두 축이고, 03–05 는 scale-down 의 안전 의미론(보호 파드 무중단, 노드 단위 제외, 강제 evict)이다.

| # | 문서 | 기능 |
| --- | --- | --- |
| 01 | [scale-up-wol-wake](01-scale-up-wol-wake.md) | pending 파드 → 적합 노드 WoL 실 wake (workload-aware proactive) |
| 02 | [scale-down-poweroff](02-scale-down-poweroff.md) | 빈 노드 cordon → 비어 있는지 재확인 → 실 poweroff |
| 03 | [do-not-disrupt-pod](03-do-not-disrupt-pod.md) | 보호 파드 무중단 + 수동 drain hard-guard → 타임아웃 뒤 Ready 복귀 |
| 04 | [do-not-disrupt-node](04-do-not-disrupt-node.md) | 노드 단위 자동 축소 제외 |
| 05 | [drain-force](05-drain-force.md) | 보호 면제 해제 강제 evict (PDB 는 여전히 존중) |
