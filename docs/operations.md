# ONP 운영 안내

[English](operations.en.md)

처음 설치한다면 [README](../README.md) 부터.

## 동작 상세

```mermaid
flowchart LR
  pod["Pending 파드"] --> ctrl
  subgraph on["항상 켜진 노드"]
    ctrl["onp-controller"] -->|"켜기 요청"| wol["onp-wol-agent"]
  end
  subgraph node["관리 대상 노드"]
    sd["onp-shutdown-agent"]
  end
  wol -->|"매직 패킷"| node
  ctrl -->|"Machine.status"| sd
  sd -->|"systemctl poweroff"| node
```

### Machine 상태

```mermaid
stateDiagram-v2
  [*] --> Off
  Off --> Booting: wake (pending 파드 또는 onp.zzzinho.github.io/wake-now)
  Booting --> Ready: Node Ready
  Off --> Ready: Node 가 이미 Ready (adopt)
  Off --> Failed: 전원 켜기가 계속 실패 / template 거절
  Booting --> Failed: boot timeout / template 거절
  Ready --> Draining: 빈 노드 (또는 onp.zzzinho.github.io/drain-now)
  Ready --> Off: 외부 요인으로 NotReady (node-loss grace 뒤)
  Draining --> ShuttingDown: 파드가 모두 내려감
  Draining --> Ready: drain timeout, 자동 scale-down 중 파드가 붙음 (uncordon)
  ShuttingDown --> Off: Node NotReady 확인
  ShuttingDown --> Failed: shutdown timeout
  Failed --> Ready: 늦게라도 Node 가 Ready (shutdown timeout 제외)
  Failed --> Off: onp.zzzinho.github.io/wake-now, 실패 뒤 Node NotReady (boot timeout, 전원 켜기 실패 제외)
```

`Failed` 는 호스트가 켜졌는지 꺼졌는지 ONP 가 알 수 없거나, 켜졌지만 풀의 template 을 받지 않는다는 뜻. Node 상태가 답을 주면 ONP 가 스스로 벗어나고, `onp.zzzinho.github.io/wake-now` 를 달면 어떤 이유로 실패했든 다시 깨움. `Machine.status` 를 손으로 고칠 일은 없음([트러블슈팅](#트러블슈팅) 참고).

### Scale-up

1. 스케줄되지 못한(`Unschedulable`) 파드 발생.
2. 컨트롤러가 `Off` 인 Machine 들 가운데 그 파드가 올라갈 수 있는 노드를 선택. 꺼진 노드의 모양은 `Machine.spec.capacity`, `Machine.spec.labels`, `NodePool.template` 으로 판단.
3. `maxNodes`·`cooldown.scaleUp` 을 확인하고 고른 Machine 에 `onp.zzzinho.github.io/wake-now` 를 붙임. Machine 컨트롤러가 이를 보고 wol-agent 에 wake 를 요청하고, 요청이 받아들여지면 Machine 을 `Booting` 으로 옮김. 요청이 실패하면 `Off` 에 머문 채 다시 시도.
4. Node 가 Ready 가 되면 `Ready` 로 옮기고, 풀의 template 라벨·taint 를 Node 에 적용하며, 이전 scale-down 에서 ONP 가 건 cordon 을 해제.

fit 판단은 시뮬레이션이고 실제 배치는 kube-scheduler 가 담당. preferred affinity, 파드 간 affinity/anti-affinity, topology spread, host port, 볼륨 개수 제한은 보지 않음. 파드가 쓰는 PVC 가 아직 없으면 어떤 노드도 깨우지 않음.

그래서 켠 노드에 파드가 올라가지 않을 수 있음. 노드가 Ready 이고 다른 워크로드 없이 2분 동안 비어 있었는데도 파드가 그대로면, ONP 는 1시간 동안 그 파드를 위해 그 노드를 깨우지 않음. 노드가 2분을 채우지 못하고 꺼지면, 비어 있던 시간을 다음에 켰을 때 이어서 계산. 맞는 다른 노드가 있으면 그 노드를 깨움. 같은 노드가 다시 헛되이 켜지면 그 노드를 깨우지 않는 시간을 두 배씩, 최대 24시간까지 연장. 깨우거나 기다릴 다른 노드가 없으면 파드에 `ScaleUpFutile` Event 발생. 이 기록은 컨트롤러 메모리에만 있어서, 컨트롤러가 재시작하면 그 파드를 위해 노드마다 한 번 더 깨울 수 있음.

### Scale-down

1. `Ready` 노드에 DaemonSet·static 파드를 빼고 아무 파드도 없으면, `consolidateAfter` 동안 그 상태가 이어지는지 확인. Ready 가 된 지 2분이 지나지 않은 노드와 Node 가 NotReady 인 노드는 대상이 아님.
2. `minNodes`·`maxConcurrent`·`cooldown.scaleDown`·`onp.zzzinho.github.io/do-not-disrupt` 를 확인.
3. 노드를 cordon 하고(`Draining`) 10초 뒤 여전히 비어 있는지 확인. cordon 이 자리 잡기 전에 파드가 붙었으면 그 파드를 내리지 않음. ONP 가 건 cordon 을 풀고 `Ready` 로 복귀(`ScaleDownAborted` Event).
4. `ShuttingDown` 으로 옮기면 shutdown-agent 가 호스트를 끔. Node 가 NotReady 가 되면 `Off`.

파드가 도는 노드를 끄려면 Machine 에 `onp.zzzinho.github.io/drain-now=true` 추가. 이 drain 만 Eviction API 로 파드를 내림. `onp.zzzinho.github.io/do-not-disrupt` 파드와 컨트롤러가 없는 파드(`kubectl run` 으로 만든 파드처럼 다시 만들어지지 않는 파드)는 `drain.force` 가 아니면 내리지 않음. `emptyDir` 볼륨이 있는 파드는 내리므로 그 볼륨의 데이터는 사라짐. 자동 scale-down 이 진행 중일 때 달아도 그때부터 운영자의 drain 으로 간주.

자세한 설계와 실패 모드는 [`docs/DESIGN.md`](DESIGN.md) 참고.

## WoL 확인

ONP 를 설치하기 전에, 꺼진 노드가 매직 패킷으로 켜지는지 확인. 깨울 노드에서 NIC 의 MAC 주소와 WoL 설정을 확인. `ethtool` 로 바꾼 설정은 재부팅하면 풀릴 수 있으니 호스트에서 영속화 필요.

```bash
ip -br link                          # NIC 이름과 MAC
sudo ethtool <nic> | grep Wake-on    # "Wake-on: g" 여야 함. 아니면 sudo ethtool -s <nic> wol g
```

[`wol-probe`](../cmd/wol-probe/main.go) 는 wol-agent 와 같은 코드로 매직 패킷 하나를 보내는 도구. Go 로 빌드해 항상 켜진 노드로 복사. 배포판의 `wakeonlan` 패키지로 보내도 됨.

```bash
git clone https://github.com/zzzinho/on-prem-node-provisioner.git && cd on-prem-node-provisioner
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/wol-probe   # 항상 켜진 노드의 아키텍처로 빌드
```

아래 명령으로 노드 비우기. `emptyDir` 을 쓰거나 컨트롤러가 없는 파드가 있으면 `kubectl drain` 이 실패함. 그 파드를 먼저 정리하고, drain 이 성공한 뒤에만 다음으로 진행.

```bash
kubectl drain worker-1 --ignore-daemonsets
```

노드를 끄고, Node 가 `NotReady` 가 되고 기기의 전원이 실제로 꺼질 때까지 대기. 꺼지는 중에 보낸 패킷은 버려질 수 있고, Node 는 꺼진 뒤에도 1분쯤 `Ready` 로 보임.

```bash
ssh -t worker-1 sudo systemctl poweroff
kubectl get node worker-1 -w         # NotReady 가 될 때까지
```

항상 켜진 노드에서 패킷 전송. Node 가 `NotReady` 에서 `Ready` 로 바뀌면 아래 명령으로 cordon 해제.

```bash
./wol-probe aa:bb:cc:dd:ee:ff        # 항상 켜진 노드에서
kubectl get node worker-1 -w         # Ready 가 될 때까지
kubectl uncordon worker-1
```

WoL 에는 응답이 없어 `wake packet sent` 는 보냈다는 뜻일 뿐. 노드가 켜지지 않으면 `./wol-probe aa:bb:cc:dd:ee:ff 192.0.2.255` 처럼 그 서브넷의 브로드캐스트 주소를 지정해 재시도. 이때만 켜지면 Machine 의 `broadcastAddress` 에 그 주소 기입. 오래 꺼져 있으면 응답하지 않는 NIC 도 있으니, 하룻밤 꺼 둔 뒤에도 한 번 더 확인.

## 이미지 직접 빌드

공개 이미지 대신 직접 빌드한 이미지를 쓰려면, 저장소를 받아 클러스터가 pull 할 수 있는 레지스트리에 업로드. `PLATFORM` 기본값은 `linux/amd64`. arm64 노드가 있으면 `linux/arm64` 나 `linux/amd64,linux/arm64` 지정. `TAG` 기본값은 차트의 `appVersion`.

```bash
make docker-push REGISTRY=<your-registry>/onp PLATFORM=linux/amd64
helm install onp ./charts/onp -n onp-system \
  --set image.registry=<your-registry> --set image.repository=onp
```

차트는 이미지를 `<image.registry>/<image.repository>/<component>:<tag>` 에서 받음. 레지스트리가 인증된 pull 을 요구한다면 설치 네임스페이스에 Secret 을 만들고 `--set "imagePullSecrets[0].name=<secret>"` 으로 지정.

## 설정

### 운영 폴리시

ONP 의 기본값은 데이터를 조용히 잃지 않는 쪽. 노드가 꺼졌는지 모호하면 `Failed` 로 멈추고, 파괴적인 동작은 명시적으로 켜야 함.

| 설정 | 위치 | 동작 |
|---|---|---|
| `minNodes` | NodePool | 풀의 켜진 노드가 이 아래로 내려가는 scale-down 을 거절. Node 가 NotReady 인 Machine 은 켜진 노드로 세지 않음. 기본 0. `maxNodes` 보다 크면 거부. |
| `maxNodes` | NodePool | 이 위로 올라가는 scale-up 을 거절. 생략하면 상한 없음. `minNodes` 이상이어야 함. |
| `disruption.consolidationPolicy` | NodePool | `WhenEmpty` 만 지원. |
| `disruption.consolidateAfter` | NodePool | 노드가 이만큼 계속 비어 있어야 끔. **`consolidationPolicy` 와 함께 설정하지 않으면 자동 scale-down 을 하지 않음.** 타이머는 Node 가 Ready 이고 Machine 이 Ready 가 된 지 2분이 지난 뒤에 시작(깨운 이유가 된 파드가 붙을 시간). Go duration 형식(`90s`, `1h30m`, `1.5h`, `0`)만 허용. `5 minutes`·`1d`·음수는 거부. |
| `disruption.maxConcurrent` | NodePool | 풀에서 동시에 drain 하는 노드 수. 기본 1. |
| `cooldown.scaleUp` / `cooldown.scaleDown` | NodePool | 풀의 wake / power-off 결정 사이 최소 간격. `consolidateAfter` 와 같은 duration 형식. |
| `drain.timeoutSeconds` | NodePool | drain 이 이 안에 끝나지 않으면 멈추고, ONP 가 건 cordon 을 푼 뒤 `Ready` 로 되돌림(`DrainTimeout` Event). 기본 300. **20 이상만 허용**: drain 은 cordon 뒤 10초를 기다린 다음 10초마다 확인하므로, 그보다 짧으면 빈 노드도 끄지 못함. 실제 evict 가 있으니 그보다 넉넉히 지정 필요. |
| `drain.force` | NodePool | `true` 면 `onp.zzzinho.github.io/drain-now=true` 로 시작한 drain 이 `onp.zzzinho.github.io/do-not-disrupt` 파드와 컨트롤러가 없는 파드도 evict 함. 컨트롤러가 없는 파드는 다시 만들어지지 않음. PDB 는 그래도 존중. 자동 scale-down 은 이 값과 상관없이 아무 파드도 evict 하지 않음. 기본 `false`. |
| `nodeRetention` | NodePool | `Delete` 면 ONP 가 끈 노드의 Node 객체를 지우고, 다음 부팅에 kubelet 이 다시 등록. 외부 요인으로 꺼진 노드, `Failed`, 운영자가 cordon·do-not-disrupt·always-on 을 표시한 Node 는 지우지 않음. 손으로 단 Node 라벨은 함께 사라지니 `template.labels`·`Machine.spec.labels` 에 기재 필요. 기본 `Retain`. |
| `template.labels` / `template.taints` | NodePool | 깨운 Node 가 Ready 가 될 때 적용. `Machine.spec.labels` 가 같은 키를 덮어씀. `onp.zzzinho.github.io/always-on` 은 적용하지 않음. taint 는 key 가 비지 않아야 하고 effect 는 `NoSchedule`·`PreferNoSchedule`·`NoExecute` 중 하나여야 함. |
| `onp.zzzinho.github.io/always-on=true` | Node 라벨 | 그 노드는 scale-down 대상에서 빠지고, 컨트롤러·wol-agent 가 배치됨. |
| `onp.zzzinho.github.io/do-not-disrupt=true` | Node / Pod 어노테이션 | Node 에 달면 자동 scale-down 에서 빠짐. Pod 에 달면 그 노드는 비지 않은 것으로 보고, 수동 drain 도 (`force` 가 아니면) 그 파드를 내리지 않음. 컨트롤러가 없는 파드는 이 어노테이션이 없어도 동일. |

### Machine 입력 검증

| 필드 | 규칙 |
|---|---|
| `nodeName` | 비어 있지 않아야 함. |
| `power.wol` | `power.provider` 가 `wol` 이면 필수. |
| `power.wol.macAddress` | 6옥텟이고 구분자는 `:` 이나 `-` 하나로 통일(`aa:bb-cc:…` 처럼 섞으면 거부). |
| `power.wol.broadcastAddress` | 생략하거나 IPv4 주소(`192.168.1.255`, 포트는 `192.168.1.255:7`). IPv6·호스트 이름은 거부. |
| `capacity` | 음수 수량(`cpu: -1`, `memory: "-1Gi"`)을 거부. 항목은 64개까지. |

### 컨트롤러 동작 (Helm values)

| 키 | 기본값 | 설명 |
|---|---|---|
| `image.registry` / `image.repository` / `image.tag` | `ghcr.io` / `zzzinho` / `""` | 이미지 경로. tag 가 비면 차트의 `appVersion`. |
| `imagePullSecrets` | `[]` | 비공개 레지스트리의 pull Secret(`- name: <secret>`). ONP 의 모든 파드에 붙음. |
| `controller.bootTimeout` | `10m` | 깨운 노드가 이 안에 Ready 가 안 되면 `Failed`. 그 사이 wake 를 다시 보냄. 노드가 늦게라도 올라올 수 있어 `Failed` 뒤에도 `bootTimeout` 동안은 그 Machine 이 `maxNodes` 자리를 잡고, 그 뒤에 해제. |
| `controller.powerOnRetryTimeout` | `30m` | 전원 켜기 요청 자체가 이만큼 계속 실패하면(wol-agent 다운, 토큰 불일치 등) `Failed` 로 옮김. 그 전까지는 15초마다 다시 시도. 마지막 요청이 실제로 닿았을 수 있어 `Failed` 뒤에도 `bootTimeout` 동안은 그 Machine 이 `maxNodes` 자리를 잡고, 그 뒤에 해제. 0 이하이면 컨트롤러가 시작하지 않음. |
| `controller.shutdownTimeout` | `5m` | 끈 노드가 이 안에 NotReady 가 안 되면 `Failed`. Node 가 Ready 인 동안은 다시 끄지 않고 사람을 기다림. 이 실패 뒤에 Node 가 NotReady 로 바뀌면 `Off` 로 옮기고, pending 파드가 있으면 다시 켬. |
| `controller.nodeLossGracePeriod` | `1m` | Ready 노드의 Node 가 이만큼 NotReady 면 `Off` 로 보고 다시 깨울 수 있게 함. `ShutdownTimeout`·`TemplateRejected` 로 `Failed` 가 된 뒤에 NotReady 로 바뀐 노드도 동일. |
| `controller.replicas` / `controller.leaderElect` | `1` / `true` | replica 가 하나여도 켜 두기. 노드가 응답하지 않으면 Kubernetes 가 다른 노드에 컨트롤러를 새로 띄우는데, 옛 컨트롤러가 아직 돌고 있을 수 있음. Lease 가 둘 중 하나만 동작하게 함. 여러 replica 에는 반드시 필요. |
| `controller.resources` | 메모리 한도 `128Mi` | 파드가 수천 개인 클러스터에서는 메모리 한도 올리기. 파드 8,000개로 잰 최고 사용량이 110~135MiB. 한도를 넘으면 컨트롤러가 재시작을 반복함(`OOMKilled`). |
| `wolAgent.port` | `9119` | wol-agent 의 포트. 1024 이상이어야 함. agent 가 호스트 네트워크에서 이 포트를 열고, Service 와 컨트롤러도 같은 번호를 사용. |
| `wolAgent.auth.enabled` | `true` | 컨트롤러와 wol-agent 사이 bearer token 인증. 차트가 토큰 Secret 을 만들고 업그레이드 때도 유지. |
| `wolAgent.auth.existingSecret` | `""` | 직접 만든 Secret(키 `token`)을 쓸 때. `helm template` 이나 Argo CD 처럼 클러스터를 조회할 수 없는 렌더러는 렌더할 때마다 새 토큰을 만들므로 이 값 지정 필요. |
| `shutdownAgent.nodeSelector` | `onp.zzzinho.github.io/managed: "true"` | shutdown-agent 배치 대상. |
| `placement.nodeSelector` | `onp.zzzinho.github.io/always-on: "true"` | 컨트롤러와 wol-agent 배치 대상. |
| `placement.tolerations` | 컨트롤 플레인 taint 2개 | 컨트롤러와 wol-agent 의 toleration. 항상 켜진 노드에 다른 taint 가 있으면 여기에 추가. `key` 없는 `operator: Exists` 를 넣으면 노드가 죽어도 컨트롤러가 옮겨 가지 않음. |

전체 값은 [`charts/onp/values.yaml`](../charts/onp/values.yaml) 참고.

### 업그레이드

0.9.0 이하에서 올린다면 아래 명령 대신 [0.9.0 이하에서 0.10 으로 옮기기](upgrade-from-0.9.md) 절차 적용.

CRD 를 먼저 적용한 다음 차트 업그레이드. Helm 은 `crds/` 의 CRD 를 최초 install 때만 설치하고 `helm upgrade` 때는 갱신하지 않음. CRD 가 옛것이면 새 컨트롤러가 쓰는 필드가 저장되지 않아(`unknown field` 로그) 상태 머신 일부가 동작하지 않을 수 있음.

```bash
helm show crds oci://ghcr.io/zzzinho/charts/onp --version <version> | kubectl apply -f -
helm upgrade onp oci://ghcr.io/zzzinho/charts/onp --version <version> -n onp-system
```

- 설치 때 준 값(`--set` 이나 `-f <values 파일>`)을 그대로 다시 지정. `--reuse-values` 는 사용 금지. 옛 차트의 기본값까지 넘겨, 새 차트에서 없어진 키가 있으면 렌더가 실패함.
- `controller.leaderElect: false` 로 돌던 컨트롤러가 있으면 `helm upgrade` 전에 `kubectl -n onp-system scale deploy/onp-controller --replicas=0` 으로 축소. 그 컨트롤러는 Lease 를 보지 않아 새 컨트롤러와 동시에 노드를 켜고 끌 수 있음. Helm 4 가 `.spec.replicas` 충돌로 실패하면 `--force-conflicts` 추가.
- 0.10.0 에서 올리면 메트릭 `onp_nodes_total` 의 이름이 `onp_machines` 로 바뀜. 라벨과 값은 동일. 대시보드와 알림의 이름 변경 필요. controller-runtime 의 메트릭 `workqueue_depth` 에는 `priority` 라벨이 추가됨.
- Argo CD 로 배포하면 `crds/` 도 함께 sync 되므로 CRD 별도 적용은 불필요. CRD 에는 `argocd.argoproj.io/sync-options: Prune=false` 가 붙어 있어, CRD 파일이 없는 리비전으로 바꿔도 Argo CD 가 CRD 를 prune 하지 않음(CRD 가 지워지면 Machine·NodePool 도 모두 지워짐).

### 제거

ONP 를 지우면 꺼진 노드를 켜 주거나 ONP 가 건 cordon 을 풀어 주는 것이 없음. 노드를 모두 켠 뒤에 제거.

**1. 자동 scale-down 을 끄고 노드를 모두 켜기.** 노드가 켜지면 ONP 가 자기 cordon 을 해제.

```bash
kubectl get nodepools.onp.zzzinho.github.io -o name \
  | xargs -I{} kubectl patch {} --type=merge -p '{"spec":{"disruption":{"consolidateAfter":null}}}'
kubectl annotate machines.onp.zzzinho.github.io --all onp.zzzinho.github.io/wake-now=true --overwrite
kubectl get machines.onp.zzzinho.github.io -w   # 모두 Ready 가 될 때까지
kubectl get nodes                               # 모두 Ready 이고 SchedulingDisabled 가 없어야 함
```

끝내 켜지지 않는 노드에 cordon 이 남았으면 2 뒤에 `kubectl uncordon <node>` 로 해제.

**2. ONP 제거.** `helm uninstall` 은 CRD 와 Machine·NodePool 을 남김.

```bash
helm uninstall onp -n onp-system --wait
```

다시 설치할 생각이면 여기서 중단. 다시 설치할 때는 [업그레이드](#업그레이드)처럼 새 버전의 CRD 를 먼저 적용. Helm 은 이미 있는 CRD 를 건너뜀.

**3. CRD 와 라벨 삭제.** CRD 를 지우면 모든 Machine 과 NodePool 이 함께 지워지고 되돌릴 수 없음. 필요하면 먼저 `kubectl get machines.onp.zzzinho.github.io,nodepools.onp.zzzinho.github.io -o yaml` 로 백업.

```bash
kubectl delete crd machines.onp.zzzinho.github.io nodepools.onp.zzzinho.github.io
kubectl label node --all onp.zzzinho.github.io/always-on- onp.zzzinho.github.io/managed- onp.zzzinho.github.io/pool-
kubectl annotate node --all onp.zzzinho.github.io/do-not-disrupt- onp.zzzinho.github.io/cordoned-by-onp-
kubectl delete namespace onp-system   # 다른 것을 함께 두지 않았을 때만
```

`template.labels`·`template.taints`·`Machine.spec.labels` 로 붙인 그 밖의 라벨과 taint 는 Node 에 남음. 필요 없으면 손으로 삭제.

## 관측성

컨트롤러는 `:8080/metrics` 로 Prometheus 메트릭을 노출.

| 메트릭 | 종류 | 설명 |
|---|---|---|
| `onp_machines{pool,state}` | gauge | 풀·상태별 Machine 수. 0.10.0 에서는 이름이 `onp_nodes_total` |
| `onp_scale_up_latency_seconds` | histogram | power-on 부터 Node Ready 까지 걸린 시간 |
| `onp_power_on_total{provider,result}` | counter | power-on 명령 수 (`result`: `success`, `error`) |
| `onp_drain_failure_total{reason}` | counter | 실패한 drain·power-off 수 (`reason`: `drain_timeout`, `shutdown_timeout`) |
| `onp_pending_unschedulable` | gauge | 노드를 기다리는 unschedulable 파드 수 |

진행 과정은 Event 로 확인 가능. 컨트롤러가 내는 Machine 의 Event 는 컨트롤러 로그에도 남음. Event 가 만료된 뒤에는 `kubectl -n onp-system logs deploy/onp-controller | grep machine-events` 로 확인.

```bash
kubectl describe machine worker-1
kubectl get events --field-selector involvedObject.kind=Machine
```

주요 Event reason: `ScaleUp`, `ScaleUpBlocked`, `ScaleUpFutile`, `NoFittingMachine`, `Waking`, `PowerOnFailed`, `PowerOnTimeout`, `Adopted`, `Ready`, `Uncordoned`, `ScaleDown`, `ScaleDownBlocked`, `ScaleDownAborted`, `Draining`, `DrainSucceeded`, `DrainTimeout`, `DrainRefused`, `PoweringOff`, `PowerOffSkipped`, `PowerOffFailed`, `PoweredOff`, `NodeLost`, `BootTimeout`, `TemplateRejected`, `ShutdownTimeout`, `NodeDeleted`, `NodeRetained`, `NodeDeleteFailed`, `CapacityDrift`, `DuplicateNode`, `PoolConflict`, `ReservedLabel`, `InvalidSelector`. 풀 크기가 바뀔 때 나는 정보성 `Membership` 만 제외. 이 목록이 코드와 맞는지는 `scripts/check-event-reasons.sh` 로 확인.

컨트롤러가 다시 확인할 때마다 같은 조건을 찾는 Event(`PowerOnFailed`, `ScaleUpBlocked`, `ScaleUpFutile`, `NoFittingMachine`, `ScaleDownBlocked`, `NodeRetained`, `NodeDeleteFailed`, `DuplicateNode`, `PoolConflict`, `ReservedLabel`, `Failed` 뒤의 `TemplateRejected`)는 처음과 메시지가 바뀔 때 곧바로 나고, 조건이 이어지는 동안에는 5분마다 다시 발생. 그래서 Event 의 count 는 시도 횟수가 아님. 시도 횟수는 로그와 `onp_power_on_total{result="error"}` 로 확인. kube-apiserver 의 `--event-ttl` 이 5분보다 짧은 클러스터에서는 다시 나기 직전에 그 Event 가 잠깐 사라질 수 있음.

## 트러블슈팅

- **노드가 깨어나지 않음**
  - 먼저 `kubectl describe pod <이름>` 으로 파드의 Event 확인. ONP 가 깨우지 않은 이유가 나옴.
    - `NoFittingMachine`: 이 파드를 위해 깨울 Machine 이 없음. Machine 마다 이유(부족한 자원, 맞지 않는 라벨·taint, 없는 PVC, 이미 켜져 있음, 꺼지는 중, `Failed`)를 다섯 대까지 표시.
    - `ScaleUpBlocked`: 맞는 Machine 이 있지만 풀이 `maxNodes` 에 도달.
    - `ScaleUpFutile`: 켠 노드가 비어 있었는데도 파드가 올라가지 않았고, 깨우거나 기다릴 다른 Machine 이 없음. 헛되이 켠 Machine 은 다시 깨우지 않을 시각을, 나머지 Machine 은 깨울 수 없는 이유를 표시. 헛되이 켠 Machine 부터 합쳐서 다섯 대까지. 파드의 `FailedScheduling` Event 에서 원인(바인딩되지 않은 PVC, topology spread, 파드 간 affinity 등)을 찾아 해결. 그 시각 전에 다시 깨우려면 파드를 다시 만들거나 Machine 에 `onp.zzzinho.github.io/wake-now` 추가.
  - 파드에 ONP 의 Event 가 없으면 `kubectl get nodepools,machines --show-labels` 확인. 다음 경우에는 파드에 Event 를 남기지 않음.
    - 파드의 `PodScheduled` condition 이 `False`, reason `Unschedulable` 이 아님. 예: 스케줄러가 아직 시도하지 않은 파드, scheduling gate 가 남은 파드, 스케줄러 오류(`SchedulerError`)가 난 파드. ONP 는 이런 파드를 보지 않음.
    - NodePool 이나 Machine 이 없거나, 어느 풀의 `machineSelector` 도 Machine 의 라벨과 맞지 않음. selector 자체가 잘못됐으면 NodePool 에 `InvalidSelector` Event 가 있음.
    - 맞는 Machine 이 있는 풀이 `cooldown.scaleUp` 을 기다리는 중. `kubectl get nodepool <이름> -o jsonpath='{.status.lastScaleUpTime} {.spec.cooldown.scaleUp}'` 의 시각에 cooldown 을 더한 때까지 그 풀의 Machine 을 깨우지 않음.
    - 맞는 Machine 이 다른 파드 때문에 이미 켜지는 중이거나 `Ready` 가 된 지 2분이 안 됨.
  - wake 요청 자체가 실패하면(wol-agent 에 닿지 않음, 토큰 불일치 등) Machine 은 `Off` 에 머물고 `PowerOnFailed` Event 발생. 컨트롤러가 15초마다 다시 시도하고(같은 에러의 `PowerOnFailed` 는 5분마다 발생), 이번 깨우기의 첫 실패부터 `controller.powerOnRetryTimeout`(기본 30분)이 지나도 실패하면 `Failed`(reason `PowerOnTimeout`)로 옮기고 wake-now 를 지움. 마지막 에러는 `PowerOnSucceeded` condition 메시지에 남음.
  - NIC 의 WoL 이 켜져 있는지 확인(`ethtool <nic> | grep Wake-on` 이 `g`). 이 설정은 재부팅 뒤 풀릴 수 있으니 호스트에서 영속화 필요.
  - wol-agent 가 뜬 노드와 대상 노드가 같은 L2 세그먼트인지 확인.
  - 일부 NIC(예: Realtek RTL8125B)은 오래 꺼져 있으면 매직 패킷에 응답하지 않는 것이 관측됨. NIC·펌웨어 특성이라 ONP 가 고칠 수 없고, ONP 는 boot timeout 뒤 `Failed` 로 처리.
  - 노드가 ICMP 를 막아도 상관없음. ONP 는 ping 이 아니라 Node Ready 로 판단.
- **깨운 노드에 파드가 스케줄되지 않음**
  - 파드가 요구하는 라벨이 Node 에 있는지 확인. ONP 는 `template.labels`·`Machine.spec.labels` 에 선언한 라벨만 붙이고, 손으로 단 라벨은 지우지 않음.
  - cordon 이 남아 있다면 누가 건 것인지 확인. ONP 는 자기가 건 cordon(`onp.zzzinho.github.io/cordoned-by-onp` 어노테이션)만 해제.
- **`CapacityDrift` 경고**: `Machine.spec.capacity` 가 Node 가 보고하는 allocatable 과 다르다는 뜻. ONP 는 고치지 않으니 `kubectl get node <이름> -o jsonpath='{.status.allocatable}'` 를 보고 spec 수정 필요.
  - cpu·memory 같은 기본 자원은 깨운 노드가 Ready 가 될 때 비교. memory 는 같은 기기에서도 부팅마다 몇 Ki 씩 달라 1Mi 차이까지는 경고하지 않음.
  - `nvidia.com/gpu` 같은 확장 자원은 노드가 `Draining` 으로 들어갈 때 비교. device plugin 은 Node 가 Ready 가 된 뒤에 등록하기 때문. 이 경고는 노드가 켜져 있던 동안 장치가 끝내 잡히지 않았거나 개수가 다르다는 뜻. fit 은 선언한 확장 자원을 그대로 믿으므로, 그 Machine 이 쓸 수 없는 장치를 요구하는 파드 때문에 깨워질 수 있음. 그 파드가 올라가지 않으면 `ScaleUpFutile` 규칙이 깨우는 간격을 늘림.
- **자동 scale-down 이 일어나지 않음**
  - `disruption.consolidationPolicy: WhenEmpty` 와 `consolidateAfter` 가 둘 다 설정돼 있는지 확인.
  - `minNodes` 나 `maxConcurrent` 에 걸리면 `ScaleDownBlocked` Event 에 이유가 나옴. `onp.zzzinho.github.io/always-on`, `onp.zzzinho.github.io/do-not-disrupt`, `cooldown.scaleDown` 은 Event 없이 막음.
  - 끄려던 노드에 파드가 붙으면 `ScaleDownAborted` Event 를 남기고 `Ready` 로 복귀. 실패가 아니므로 `onp_drain_failure_total` 로 세지 않음. 노드가 다시 `consolidateAfter` 동안 비어 있으면 끔.
  - 빈 노드에 cordon 을 걸지 못해도(admission webhook 이 Node 수정을 거부하는 경우 등) `ScaleDownAborted` 가 나고, 메시지에 `not cordoned` 가 나옴. 거부된 이유는 컨트롤러 로그의 `cordon node` 에러에 있음. 원인을 고칠 때까지 `consolidateAfter` 와 `cooldown.scaleDown` 간격으로 되풀이.
- **`drain-now` 로 끈 노드가 곧바로 다시 켜짐**: 내린 파드가 갈 다른 노드가 없어 ONP 가 그 파드를 위해 노드를 깨운 것.
- **shutdown-agent 가 뜨지 않음**: 노드에 `onp.zzzinho.github.io/managed=true` 가 있는지, 네임스페이스가 privileged 파드를 허용하는지 확인.
- **Machine 이 `Failed`**: `kubectl describe machine <이름>` 의 `Ready` condition 에서 reason 을 보고 원인 해결. status 수동 수정 금지.

  | reason | ONP 가 스스로 하는 일 | 확인할 것 |
  |---|---|---|
  | `BootTimeout`, `PowerOnTimeout` | Node 가 늦게라도 Ready 가 되면(손으로 켠 경우 포함) `Ready` 로 옮김. 계속 꺼져 있으면 `Failed` 에 남고, 스스로 다시 깨우지 않음. | 위 "노드가 깨어나지 않음" |
  | `TemplateRejected` | 1분마다 template 을 다시 적용하고, 받아들여지면 `Ready` 로 옮김. Node 가 꺼지면 `Off` 로 옮김. | Event 메시지에 나온 `template.labels`·`template.taints`·`Machine.spec.labels` 값 |
  | `ShutdownTimeout` | Node 가 이 실패 뒤에 NotReady 로 바뀌면 `Off` 로 옮김. 그 밖에는 대기. 켜진 채 네트워크만 끊긴 노드일 수 있기 때문. | shutdown-agent 가 그 노드에 떠 있는지, 호스트가 실제로 켜져 있는지 |

  원인을 고쳤으면 어느 reason 이든 `onp.zzzinho.github.io/wake-now` 로 다시 깨우기. Node 가 Ready 면 그대로 `Ready` 로 편입하고, 아니면 ONP 가 전원을 켬. ONP 가 건 cordon 은 `Ready` 가 될 때 풀고, 운영자가 건 cordon 은 그대로 유지.

  ```bash
  kubectl annotate machine worker-1 onp.zzzinho.github.io/wake-now=true
  ```

  `Failed` 인 Machine 에 단 `onp.zzzinho.github.io/drain-now` 는 ONP 가 `DrainRefused` Event 를 남기고 삭제.

  `BootTimeout`·`PowerOnTimeout` 으로 `Failed` 가 된 Machine 은 `bootTimeout` 동안만 `maxNodes` 자리를 차지. 그 뒤에 노드가 올라오면(손으로 켠 경우 포함) 그 사이 깨운 다른 Machine 과 합쳐 `maxNodes` 를 넘을 수 있고, ONP 는 상한을 넘겼다는 이유로 노드를 끄지 않음. 손으로 켜거나 `wake-now` 를 달기 전에 풀에 켜진 노드 수 확인.
- **`DrainTimeout` Event 가 남**: drain 이 `drain.timeoutSeconds` 안에 끝나지 않아 노드를 끄지 않고 `Ready` 로 되돌렸다는 뜻. Event 와 `DrainSucceeded` condition 의 메시지에 노드에 남은 파드가 세 개까지 이유와 함께 나옴. 컨트롤러가 없는 파드와 `onp.zzzinho.github.io/do-not-disrupt` 파드가 먼저 나오고, evict 가 허용되지 않은 파드(PodDisruptionBudget 을 확인), 아직 종료 중인 파드가 뒤를 이음. 앞의 둘은 파드를 지우거나 `drain.force` 로 내릴 것. 파드가 남아 있는 동안 자동 scale-down 은 이 노드를 다시 고르지 않음.

- **업그레이드 뒤 새 CRD 필드가 보이지 않음**: [업그레이드](#업그레이드) 참고. `kubectl explain` 결과가 낡았다면 `~/.kube/cache` 를 지우고 다시 확인.

## 현재 한계

- 전원 켜기는 Wake-on-LAN 만 구현됨. IPMI·Redfish 는 `PowerProvider` 인터페이스 자리만 있고 구현이 없음. 전원 끄기는 항상 shutdown-agent 를 거침.
- 깨우기에 실패한 Machine 을 ONP 가 자동으로 다시 깨우지 않음. 늦게라도 Node 가 Ready 가 되지 않으면 `onp.zzzinho.github.io/wake-now` 로 다시 깨워야 함.
- 파드가 올라가지 않은 노드의 기록은 파드마다 따로 둠. 올라가지 못하는 파드가 서로 다른 때에 생기면 파드마다 노드를 따로 깨움. CronJob 이 만드는 파드도 마찬가지.
- 켤 노드는 pending 파드마다 하나씩 선택. 같은 노드에 맞는 파드가 여럿이면 노드를 차례로 켬. 맞는 노드가 켜지는 중이거나 Ready 가 된 지 2분이 지나지 않았으면 다음 노드를 켜지 않음.
- WoL 은 응답이 없는 프로토콜이라, 노드가 켜지지 않은 이유(패킷 미도달, BIOS 설정, 부팅 실패)를 ONP 가 구분하지 못함.
