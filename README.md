# ONP — On-Prem Node Provisioner

[English](README.en.md)

[![CI](https://github.com/zzzinho/on-prem-node-provisioner/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/zzzinho/on-prem-node-provisioner/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.26-00ADD8.svg)](go.mod)
[![API](https://img.shields.io/badge/API-onp.zzzinho.github.io%2Fv1alpha1-orange.svg)](api/v1alpha1)

ONP 는 꺼져 있는 on-prem 물리 노드를 필요할 때 Wake-on-LAN 으로 켜고, 비면 drain 한 뒤 전원을 끄는 Kubernetes 컨트롤러입니다. 어떤 노드를 켤지는 노드 사용률이 아니라 스케줄되지 못한 파드의 spec 을 보고 정합니다.

클라우드 오토스케일러가 VM 을 만들고 지우는 자리에서, ONP 는 이미 클러스터에 join 된 물리 서버의 전원만 다룹니다.

## 주요 특징

- **워크로드 기반 scale-up**: pending 파드의 nodeSelector·required node affinity·taint 허용·리소스 요청을 꺼진 노드의 모양과 맞춰 보고, 그 파드가 실제로 올라갈 수 있는 노드만 켭니다.
- **안전한 scale-down**: 빈 노드만 cordon 한 뒤 끄고, 그 사이 파드가 붙으면 그만둡니다. 운영자가 요청한 drain 은 Eviction API 로 파드를 내립니다(PodDisruptionBudget 존중). drain 이 끝나지 않으면 전원을 끄지 않고 되돌리며, 꺼졌는지 확인하지 못하면 `Failed` 로 멈춥니다.
- **선언적 CRD**: 정책은 `NodePool`, 물리 노드 하나는 `Machine` 으로 선언합니다. 상태 머신은 `Machine.status` 에 있어 컨트롤러가 재시작해도 이어서 동작합니다.
- **교체 가능한 전원 제어**: 전원 켜기는 `PowerProvider` 인터페이스 뒤에 있습니다. 현재 구현은 Wake-on-LAN 하나입니다.

## 동작 방식

ONP 는 세 컴포넌트로 나뉩니다. WoL 매직 패킷은 L2 브로드캐스트라 호스트 네트워크가 필요하고, 전원을 끄려면 대상 노드 위에서 특권 명령을 실행해야 합니다. 이 둘을 컨트롤러와 합치면 권한이 과해지므로 따로 둡니다.

```mermaid
flowchart LR
  crd[("Machine / NodePool<br/>(onp.zzzinho.github.io/v1alpha1)")]
  subgraph cp["항상 켜진 노드 (onp.zzzinho.github.io/always-on=true)"]
    ctrl["onp-controller<br/>Deployment"]
    wol["onp-wol-agent<br/>DaemonSet · hostNetwork"]
  end
  subgraph mn["관리 대상 노드 (onp.zzzinho.github.io/managed=true)"]
    sd["onp-shutdown-agent<br/>DaemonSet · privileged"]
  end
  ctrl -->|"watch / update"| crd
  ctrl -->|"HTTP POST /wake (bearer token)"| wol
  wol -->|"WoL 매직 패킷 (L2 브로드캐스트)"| mn
  sd -->|"자기 노드의 Machine watch"| crd
  sd -->|"nsenter systemctl poweroff"| mn
```

| 컴포넌트 | 배포 | 하는 일 |
|---|---|---|
| `onp-controller` | Deployment | `Pod`·`Node`·`Machine`·`NodePool` 을 watch 하며 상태 머신을 구동합니다. 켤 노드·끌 노드를 고르고 drain 을 진행합니다. |
| `onp-wol-agent` | DaemonSet, `hostNetwork: true` | `POST /wake` 를 받아 같은 L2 세그먼트로 매직 패킷을 보냅니다. Kubernetes API 는 쓰지 않습니다. |
| `onp-shutdown-agent` | DaemonSet, `privileged: true`, `hostPID: true` | 자기 노드의 `Machine` 이 `ShuttingDown` 이 되면 호스트에서 `systemctl poweroff` 를 실행합니다. |

컨트롤러와 shutdown-agent 는 직접 통신하지 않고 `Machine.status` 를 통해 조율합니다.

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

`Failed` 는 호스트가 켜졌는지 꺼졌는지 ONP 가 알 수 없거나, 켜졌지만 풀의 template 을 받지 않는다는 뜻입니다. Node 상태가 답을 주면 ONP 가 스스로 벗어나고, `onp.zzzinho.github.io/wake-now` 를 달면 어떤 이유로 실패했든 다시 깨웁니다. `Machine.status` 를 손으로 고칠 일은 없습니다([트러블슈팅](#트러블슈팅) 참고).

### Scale-up

1. 스케줄되지 못한(`Unschedulable`) 파드가 생깁니다.
2. 컨트롤러가 `Off` 인 Machine 들 가운데 그 파드가 올라갈 수 있는 노드를 고릅니다. 꺼진 노드의 모양은 `Machine.spec.capacity`, `Machine.spec.labels`, `NodePool.template` 으로 판단합니다.
3. `maxNodes`·`cooldown.scaleUp` 을 확인하고 고른 Machine 에 `onp.zzzinho.github.io/wake-now` 를 답니다. Machine 컨트롤러가 이를 보고 wol-agent 에 wake 를 요청하고, 요청이 받아들여지면 Machine 을 `Booting` 으로 옮깁니다. 요청이 실패하면 `Off` 에 머문 채 다시 시도합니다.
4. Node 가 Ready 가 되면 `Ready` 로 옮기고, 풀의 template 라벨·taint 를 Node 에 적용하며, 이전 scale-down 에서 ONP 가 건 cordon 을 풉니다.

fit 판단은 시뮬레이션이고 실제 배치는 kube-scheduler 가 합니다. preferred affinity, 파드 간 affinity/anti-affinity, topology spread, host port, 볼륨 개수 제한은 보지 않습니다. 파드가 쓰는 PVC 가 아직 없으면 어떤 노드도 깨우지 않습니다.

그래서 켠 노드에 파드가 올라가지 않을 수 있습니다. 노드가 Ready 이고 다른 워크로드 없이 2분 동안 비어 있었는데도 파드가 그대로면, ONP 는 1시간 동안 그 파드를 위해 그 노드를 깨우지 않습니다. 노드가 2분을 채우지 못하고 꺼지면, 비어 있던 시간을 다음에 켰을 때 이어서 셉니다. 맞는 다른 노드가 있으면 그 노드를 깨웁니다. 같은 노드가 다시 헛되이 켜지면 그 노드를 깨우지 않는 시간을 두 배씩, 최대 24시간까지 늘립니다. 깨우거나 기다릴 다른 노드가 없으면 파드에 `ScaleUpFutile` Event 가 납니다. 이 기록은 컨트롤러 메모리에만 있어서, 컨트롤러가 재시작하면 그 파드를 위해 노드마다 한 번 더 깨울 수 있습니다.

### Scale-down

1. `Ready` 노드에 DaemonSet·static 파드를 빼고 아무 파드도 없으면, `consolidateAfter` 동안 그 상태가 이어지는지 봅니다. Ready 가 된 지 2분이 지나지 않은 노드와 Node 가 NotReady 인 노드는 대상이 아닙니다.
2. `minNodes`·`maxConcurrent`·`cooldown.scaleDown`·`onp.zzzinho.github.io/do-not-disrupt` 를 확인합니다.
3. 노드를 cordon 하고(`Draining`) 10초 뒤 여전히 비어 있는지 확인합니다. cordon 이 자리 잡기 전에 파드가 붙었으면 그 파드를 내리지 않습니다. ONP 가 건 cordon 을 풀고 `Ready` 로 돌아갑니다(`ScaleDownAborted` Event).
4. `ShuttingDown` 으로 옮기면 shutdown-agent 가 호스트를 끕니다. Node 가 NotReady 가 되면 `Off` 입니다.

파드가 도는 노드를 끄려면 Machine 에 `onp.zzzinho.github.io/drain-now=true` 를 답니다. 이 drain 만 Eviction API 로 파드를 내립니다. `onp.zzzinho.github.io/do-not-disrupt` 파드와 컨트롤러가 없는 파드(`kubectl run` 으로 만든 파드처럼 다시 만들어지지 않는 파드)는 `drain.force` 가 아니면 내리지 않습니다. `emptyDir` 볼륨이 있는 파드는 내리므로 그 볼륨의 데이터는 사라집니다. 자동 scale-down 이 진행 중일 때 달아도 그때부터 운영자의 drain 으로 봅니다.

자세한 설계와 실패 모드는 [`docs/DESIGN.md`](docs/DESIGN.md) 에 있습니다.

## 요구 사항

- **이미 join 된 노드**: ONP 는 OS·kubelet 설치나 클러스터 join 을 하지 않습니다. 켜고 끌 노드는 한 번 join 돼 있어야 하고, 켜지면 kubelet 이 다시 Ready 를 보고해야 합니다.
- **항상 켜진 노드 하나 이상**: 컨트롤러와 wol-agent 가 이 노드에 뜹니다. 컨트롤 플레인 노드가 보통 이 역할을 합니다.
- **같은 L2 세그먼트**: wol-agent 가 뜨는 노드와 깨울 노드가 브로드캐스트가 닿는 같은 네트워크에 있어야 합니다. 매직 패킷은 라우터를 넘지 못합니다.
- **Wake-on-LAN**: 깨울 노드의 BIOS/UEFI 와 NIC 에서 WoL 이 켜져 있어야 합니다(`ethtool -s <nic> wol g`).
- **systemd 호스트**: shutdown-agent 는 호스트의 `systemctl poweroff` 로 전원을 끕니다.
- **privileged 파드 허용**: shutdown-agent 가 privileged 이므로, Pod Security Admission 을 강제하는 클러스터라면 설치 네임스페이스에 `privileged` 를 허용해야 합니다.
- **Helm 3 이상**, 컨테이너 이미지를 올릴 레지스트리.

ONP 는 client-go v0.34 / controller-runtime v0.22 로 빌드되며, 실하드웨어 검증은 microk8s 클러스터에서 했습니다. 그 밖의 배포판·버전 호환성은 아직 정리하지 않았습니다.

## 빠른 시작

### 1. 이미지 빌드와 푸시

게시된 이미지나 Helm 저장소는 아직 없습니다. 저장소를 받아 클러스터가 pull 할 수 있는 레지스트리로 세 이미지를 빌드·푸시합니다.

```bash
git clone https://github.com/zzzinho/on-prem-node-provisioner.git
cd on-prem-node-provisioner
make docker-push REGISTRY=<your-registry>/onp
```

이미지는 `<REGISTRY>/<component>:<TAG>` 로 태깅됩니다. `TAG` 기본값은 차트의 `appVersion` 과 같고, `PLATFORM` 기본값은 `linux/amd64` 입니다. shutdown-agent 는 `nsenter` 가 든 별도 런타임 단계로 빌드되며, Makefile 이 알아서 처리합니다.

### 2. 노드 라벨

```bash
# 컨트롤러와 wol-agent 가 뜰 항상 켜진 노드. 이 라벨이 있는 노드는 scale-down 대상에서도 빠집니다.
kubectl label node <always-on-node> onp.zzzinho.github.io/always-on=true

# ONP 가 켜고 끌 노드. shutdown-agent 가 이 라벨로 배치됩니다.
kubectl label node worker-1 onp.zzzinho.github.io/managed=true
```

> `nodeRetention: Delete` 풀이라면 Node 에 손으로 단 라벨은 ONP 가 노드를 끌 때 Node 와 함께 지워집니다. `onp.zzzinho.github.io/managed=true` 를 `NodePool.spec.template.labels`(또는 `Machine.spec.labels`)에도 적어 두세요. 빠지면 다시 깨운 노드에 shutdown-agent 가 뜨지 않아, 다음 scale-down 이 shutdown timeout 뒤 `Failed` 가 됩니다.

### 3. Helm 설치

```bash
kubectl create namespace onp-system
# Pod Security Admission 을 강제하는 클러스터라면
kubectl label ns onp-system pod-security.kubernetes.io/enforce=privileged

helm install onp ./charts/onp -n onp-system \
  --set image.registry=<your-registry> \
  --set image.repository=onp
```

차트는 이미지를 `<image.registry>/<image.repository>/<component>:<tag>` 에서 받습니다. 1단계의 `REGISTRY` 와 같은 경로가 되도록 두 값을 함께 지정하세요. 기본값(`ghcr.io/zzzinho`)에는 게시된 이미지가 없습니다. 레지스트리가 인증된 pull 을 요구한다면 설치 네임스페이스에 Secret 을 만들고 `--set "imagePullSecrets[0].name=<secret>"` 으로 지정합니다.

설치가 끝나면 컨트롤러와 wol-agent 가 Running 인지 확인합니다. shutdown-agent 는 `onp.zzzinho.github.io/managed=true` 노드가 켜져 있을 때만 뜹니다.

```bash
kubectl -n onp-system get deploy,ds,pods
```

### 4. NodePool 과 Machine 작성

```yaml
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: NodePool
metadata:
  name: edge
spec:
  minNodes: 0                    # scale-down 하한 (이 수를 채우려고 켜지는 않음)
  maxNodes: 5                    # 켤 수 있는 상한 (생략 시 무제한)
  machineSelector:
    matchLabels: { onp.zzzinho.github.io/pool: edge }
  template:
    labels: { onp.zzzinho.github.io/pool: edge }  # 깨운 Node 에 붙일 라벨, fit 판단에도 씀
  disruption:
    consolidationPolicy: WhenEmpty
    consolidateAfter: 5m         # 미설정이면 자동 scale-down 을 하지 않음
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
  labels: { onp.zzzinho.github.io/pool: edge }  # 위 풀의 machineSelector 와 맞아야 함
spec:
  nodeName: worker-1             # 이 Machine 이 가리키는 Node 이름
  capacity: { cpu: "8", memory: 32Gi }  # 꺼져 있을 때 fit 판단에 쓰는 용량
  power:
    provider: wol
    wol:
      macAddress: "aa:bb:cc:dd:ee:ff"
      # broadcastAddress: 192.168.1.255  # IPv4 주소(포트는 :7 처럼). 생략 시 255.255.255.255
```

```bash
kubectl apply -f nodepool-and-machine.yaml
kubectl get nodepools,machines
```

`Machine` 과 `NodePool` 은 cluster-scoped 리소스입니다. 잘못 적은 값(형식이 틀린 MAC·duration, `minNodes` > `maxNodes` 등)은 `kubectl apply` 때 거부됩니다. 규칙은 아래 설정 표와 `kubectl explain nodepool.spec` 에 있습니다. 주석이 달린 예시는 [`config/samples/`](config/samples/) 에 있습니다.

### 5. 동작 확인

풀의 노드가 꺼진 상태에서 그 풀을 요구하는 파드를 만들면 노드가 깨어납니다.

```bash
kubectl run demo --image=nginx \
  --overrides='{"spec":{"nodeSelector":{"onp.zzzinho.github.io/pool":"edge"}}}'
kubectl get machines -w          # Off → Booting → Ready
```

파드를 지우면 `consolidateAfter` 와 2분의 정착 시간이 지난 뒤 노드가 `Draining → ShuttingDown → Off` 로 꺼집니다.

수동으로도 트리거할 수 있습니다.

```bash
kubectl annotate machine worker-1 onp.zzzinho.github.io/wake-now=true    # 켜기
kubectl annotate machine worker-1 onp.zzzinho.github.io/drain-now=true   # drain 후 끄기
```

위의 `demo` 는 컨트롤러가 없는 파드라 drain 이 내리지 않습니다. 끄기를 시험하려면 먼저 지우세요.

## 설정

### 운영 폴리시

ONP 의 기본값은 데이터를 조용히 잃지 않는 쪽입니다. 노드가 꺼졌는지 모호하면 `Failed` 로 멈추고, 파괴적인 동작은 명시적으로 켜야 합니다.

| 설정 | 위치 | 동작 |
|---|---|---|
| `minNodes` | NodePool | 풀의 켜진 노드가 이 아래로 내려가는 scale-down 을 거절합니다. Node 가 NotReady 인 Machine 은 켜진 노드로 세지 않습니다. 기본 0. `maxNodes` 보다 크면 거부합니다. |
| `maxNodes` | NodePool | 이 위로 올라가는 scale-up 을 거절합니다. 생략하면 상한 없음. `minNodes` 이상이어야 합니다. |
| `disruption.consolidationPolicy` | NodePool | `WhenEmpty` 만 지원합니다. |
| `disruption.consolidateAfter` | NodePool | 노드가 이만큼 계속 비어 있어야 끕니다. **`consolidationPolicy` 와 함께 설정하지 않으면 자동 scale-down 을 하지 않습니다.** 타이머는 Node 가 Ready 이고 Machine 이 Ready 가 된 지 2분이 지난 뒤에 시작합니다(깨운 이유가 된 파드가 붙을 시간). Go duration 형식(`90s`, `1h30m`, `1.5h`, `0`)만 받습니다. `5 minutes`·`1d`·음수는 거부합니다. |
| `disruption.maxConcurrent` | NodePool | 풀에서 동시에 drain 하는 노드 수. 기본 1. |
| `cooldown.scaleUp` / `cooldown.scaleDown` | NodePool | 풀의 wake / power-off 결정 사이 최소 간격. `consolidateAfter` 와 같은 duration 형식입니다. |
| `drain.timeoutSeconds` | NodePool | drain 이 이 안에 끝나지 않으면 멈추고, ONP 가 건 cordon 을 푼 뒤 `Ready` 로 되돌립니다(`DrainTimeout` Event). 기본 300. **20 이상만 받습니다**: drain 은 cordon 뒤 10초를 기다린 다음 10초마다 확인하므로, 그보다 짧으면 빈 노드도 끄지 못합니다. 검증이 없던 버전에서 저장된 20 미만의 값은 20 으로 봅니다. 실제 evict 가 있으니 그보다 넉넉히 주세요. |
| `drain.force` | NodePool | `true` 면 `onp.zzzinho.github.io/drain-now=true` 로 시작한 drain 이 `onp.zzzinho.github.io/do-not-disrupt` 파드와 컨트롤러가 없는 파드도 evict 합니다. 컨트롤러가 없는 파드는 다시 만들어지지 않습니다. PDB 는 그래도 존중합니다. 자동 scale-down 은 이 값과 상관없이 아무 파드도 evict 하지 않습니다. 기본 `false`. |
| `nodeRetention` | NodePool | `Delete` 면 ONP 가 끈 노드의 Node 객체를 지우고, 다음 부팅에 kubelet 이 다시 등록합니다. 외부 요인으로 꺼진 노드, `Failed`, 운영자가 cordon·do-not-disrupt·always-on 을 표시한 Node 는 지우지 않습니다. 손으로 단 Node 라벨은 함께 사라지니 `template.labels`·`Machine.spec.labels` 에 적어 두세요. 기본 `Retain`. |
| `template.labels` / `template.taints` | NodePool | 깨운 Node 가 Ready 가 될 때 적용합니다. `Machine.spec.labels` 가 같은 키를 덮어씁니다. `onp.zzzinho.github.io/always-on` 은 적용하지 않습니다. taint 는 key 가 비지 않아야 하고 effect 는 `NoSchedule`·`PreferNoSchedule`·`NoExecute` 중 하나여야 합니다. |
| `onp.zzzinho.github.io/always-on=true` | Node 라벨 | 그 노드는 scale-down 대상에서 빠지고, 컨트롤러·wol-agent 가 배치됩니다. |
| `onp.zzzinho.github.io/do-not-disrupt=true` | Node / Pod 어노테이션 | Node 에 달면 자동 scale-down 에서 빠집니다. Pod 에 달면 그 노드는 비지 않은 것으로 보고, 수동 drain 도 (`force` 가 아니면) 그 파드를 내리지 않습니다. 컨트롤러가 없는 파드는 이 어노테이션이 없어도 같습니다. |

### Machine 입력 검증

| 필드 | 규칙 |
|---|---|
| `nodeName` | 비어 있지 않아야 합니다. |
| `power.wol` | `power.provider` 가 `wol` 이면 필수입니다. |
| `power.wol.macAddress` | 6옥텟이고 구분자는 `:` 이나 `-` 하나로 통일합니다(`aa:bb-cc:…` 처럼 섞으면 거부). |
| `power.wol.broadcastAddress` | 생략하거나 IPv4 주소(`192.168.1.255`, 포트는 `192.168.1.255:7`). IPv6·호스트 이름은 거부합니다. |
| `capacity` | 음수 수량(`cpu: -1`, `memory: "-1Gi"`)을 거부합니다. 항목은 64개까지입니다. |

### 컨트롤러 동작 (Helm values)

| 키 | 기본값 | 설명 |
|---|---|---|
| `image.registry` / `image.repository` / `image.tag` | `ghcr.io` / `zzzinho` / `""` | 이미지 경로. tag 가 비면 차트의 `appVersion`. |
| `imagePullSecrets` | `[]` | 비공개 레지스트리의 pull Secret(`- name: <secret>`). ONP 의 모든 파드에 붙습니다. |
| `controller.bootTimeout` | `10m` | 깨운 노드가 이 안에 Ready 가 안 되면 `Failed`. 그 사이 wake 를 다시 보냅니다. 노드가 늦게라도 올라올 수 있어 `Failed` 뒤에도 `bootTimeout` 동안은 그 Machine 이 `maxNodes` 자리를 잡고, 그 뒤에 풉니다. |
| `controller.powerOnRetryTimeout` | `30m` | 전원 켜기 요청 자체가 이만큼 계속 실패하면(wol-agent 다운, 토큰 불일치 등) `Failed` 로 옮깁니다. 그 전까지는 15초마다 다시 시도합니다. 마지막 요청이 실제로 닿았을 수 있어 `Failed` 뒤에도 `bootTimeout` 동안은 그 Machine 이 `maxNodes` 자리를 잡고, 그 뒤에 풉니다. 0 이하이면 컨트롤러가 시작하지 않습니다. |
| `controller.shutdownTimeout` | `5m` | 끈 노드가 이 안에 NotReady 가 안 되면 `Failed`. Node 가 Ready 인 동안은 다시 끄지 않고 사람을 기다립니다. 이 실패 뒤에 Node 가 NotReady 로 바뀌면 `Off` 로 옮기고, pending 파드가 있으면 다시 켭니다. |
| `controller.nodeLossGracePeriod` | `1m` | Ready 노드의 Node 가 이만큼 NotReady 면 `Off` 로 보고 다시 깨울 수 있게 합니다. `ShutdownTimeout`·`TemplateRejected` 로 `Failed` 가 된 뒤에 NotReady 로 바뀐 노드도 같습니다. |
| `controller.replicas` / `controller.leaderElect` | `1` / `true` | replica 가 하나여도 켜 둡니다. 노드가 응답하지 않으면 Kubernetes 가 다른 노드에 컨트롤러를 새로 띄우는데, 옛 컨트롤러가 아직 돌고 있을 수 있습니다. Lease 가 둘 중 하나만 동작하게 합니다. 여러 replica 에는 반드시 필요합니다. |
| `wolAgent.port` | `9119` | wol-agent 의 포트. 1024 이상이어야 합니다. agent 가 호스트 네트워크에서 이 포트를 열고, Service 와 컨트롤러도 같은 번호를 씁니다. |
| `wolAgent.auth.enabled` | `true` | 컨트롤러와 wol-agent 사이 bearer token 인증. 차트가 토큰 Secret 을 만들고 업그레이드 때도 유지합니다. |
| `wolAgent.auth.existingSecret` | `""` | 직접 만든 Secret(키 `token`)을 쓸 때. `helm template` 이나 Argo CD 처럼 클러스터를 조회할 수 없는 렌더러는 렌더할 때마다 새 토큰을 만들므로 이 값을 지정하세요. |
| `shutdownAgent.nodeSelector` | `onp.zzzinho.github.io/managed: "true"` | shutdown-agent 배치 대상. |
| `placement.nodeSelector` | `onp.zzzinho.github.io/always-on: "true"` | 컨트롤러와 wol-agent 배치 대상. |
| `placement.tolerations` | 컨트롤 플레인 taint 2개 | 컨트롤러와 wol-agent 의 toleration. 항상 켜진 노드에 다른 taint 가 있으면 여기에 더합니다. `key` 없는 `operator: Exists` 를 넣으면 노드가 죽어도 컨트롤러가 옮겨 가지 않습니다. |

전체 값은 [`charts/onp/values.yaml`](charts/onp/values.yaml) 에 있습니다.

### 업그레이드

0.9.0 이하에서 올린다면 아래 명령 대신 [API 그룹 이름](#090-이하에서-올릴-때-api-그룹-이름) 절차를 따릅니다.

```bash
helm upgrade onp ./charts/onp -n onp-system \
  --set image.registry=<your-registry> \
  --set image.repository=onp
kubectl apply -f charts/onp/crds/
```

설치 때 준 값(`--set` 이나 `-f <values 파일>`)을 그대로 다시 줍니다. `--reuse-values` 는 쓰지 않습니다. 옛 차트의 기본값까지 넘겨, 새 차트에서 없어진 키가 있으면 렌더가 실패합니다.

Helm 은 `helm upgrade` 때 `crds/` 의 CRD 를 갱신하지 않습니다(최초 install 때만 설치). 새 버전이 CRD 를 바꿨다면 업그레이드 뒤 직접 적용하세요. 적용하지 않으면 컨트롤러가 `unknown field` 를 기록하고 상태 머신 일부가 동작하지 않을 수 있습니다.

Argo CD 로 배포하면 `crds/` 도 함께 sync 되므로 CRD 를 따로 적용하지 않습니다. CRD 에는 `argocd.argoproj.io/sync-options: Prune=false` 가 붙어 있어, CRD 파일이 없는 리비전으로 바꿔도 Argo CD 가 CRD 를 prune 하지 않습니다(CRD 가 지워지면 Machine·NodePool 도 모두 지워집니다).

#### 0.9.0 이하에서 올릴 때: API 그룹 이름

API 그룹과 ONP 의 라벨·어노테이션 접두사가 `onp.io` 에서 `onp.zzzinho.github.io` 로 바뀌었습니다. `onp.io` 는 프로젝트가 소유한 도메인이 아닙니다. 새 버전은 옛 이름을 읽지 않고, 기존 Machine·NodePool 은 자동으로 넘어오지 않습니다. 이 업그레이드는 `helm upgrade` 로 하지 않습니다. `helm upgrade` 는 `crds/` 의 새 CRD 를 설치하지 않습니다.

순서를 지키세요. 옛 컨트롤러와 새 컨트롤러는 leader election 의 Lease 이름이 달라 서로를 막지 않습니다. 옛 ONP 를 지운 뒤에 새 객체를 만듭니다. 두 CRD 가 함께 있는 동안에는 `machines` 가 어느 쪽인지 알 수 없으므로 `machines.onp.io` 처럼 그룹까지 적습니다. 아래 예의 네임스페이스와 release 이름은 `onp-system` 과 `onp` 입니다. `kubectl`, `jq`, 저장소의 새 버전이 필요합니다.

**1. 백업하고 새 매니페스트를 만듭니다.**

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

status 와 어노테이션은 옮기지 않습니다. `onp.io/pool` 처럼 직접 정한 라벨과 taint 는 ONP 가 읽지 않으므로 그대로 둡니다. 매니페스트를 Git 에 두고 있다면 `apiVersion` 과 `onp.io/managed` 를 고친 새 파일을 준비만 하고, 5에서 반영합니다. 새 CRD 가 설치되기 전에 반영하면 적용이 실패합니다. `onp-values.yaml` 에 `onp.io/` 키가 있으면 새 이름으로 바꾸고, 4의 "바뀐 Helm 값" 목록대로 고칩니다. Argo CD 로 배포했다면 Application 의 Helm 값을 똑같이 고칩니다. 옛 키를 남기면 새 기본값과 합쳐져, 6에서 옛 라벨을 지울 때 ONP 파드가 갈 노드를 잃습니다.

0.8.6 이하라면 새 CRD 가 거부하는 값이 있을 수 있습니다. 지금 `./scripts/check-existing-objects.sh` 로 찾아 `onp-new-*.json` 을 고칩니다. 읽기만 하는 스크립트이고, 새 CRD 를 설치하기 전에 돌립니다.

**2. 옛 ONP 로 모든 노드를 켭니다.** 먼저 자동 scale-down 을 끕니다.

```bash
kubectl get nodepools.onp.io -o name \
  | xargs -I{} kubectl patch {} --type=merge -p '{"spec":{"disruption":{"consolidateAfter":null}}}'
kubectl annotate machines.onp.io --all onp.io/wake-now=true --overwrite
kubectl get machines.onp.io -w   # 모두 Ready 가 될 때까지
```

0.8.6 이하에서 `Failed` 인 Machine 은 `wake-now` 를 무시합니다. 그 Machine 과 끝내 켜지지 않는 노드는 기다리지 말고 3으로 갑니다.

켜 두고 옮기면 옛 컨트롤러가 자기 cordon 을 풀고, `nodeRetention: Delete` 풀의 Node 가 다시 등록됩니다. 꺼진 채 옮기면 새 ONP 는 옛 cordon 표시를 운영자의 cordon 으로 봐서 그 노드를 깨우지 않습니다. 지워진 Node 의 기록(`status.lastNode`)도 사라져, `kubernetes.io/os` 같은 kubelet 라벨을 고르는 파드로는 깨우지 않습니다.

**3. 새 키를 함께 답니다.** 옛 키는 아직 지우지 않습니다. 새 ONP 는 새 키만 읽으므로, 빠뜨리면 항상 켜진 노드도 drain 할 수 있습니다.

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

Deployment 같은 파드 템플릿에도 새 어노테이션을 더합니다. 그러지 않으면 다시 만들어진 파드가 보호를 잃습니다.

kubelet 의 `--node-labels` 로 `onp.io/managed` 나 `onp.io/always-on` 을 단다면 거기에도 새 라벨을 더합니다. 그러지 않으면 꺼지면서 지워졌다가 다시 등록된 Node 에 새 라벨이 없어, shutdown-agent 가 뜨지 않고 끄기가 실패합니다.

**4. 옛 ONP 를 지우고 새 버전을 설치합니다.** 새 버전의 이미지를 먼저 준비합니다. 직접 빌드한다면 옛 이미지와 다른 태그를 씁니다. 같은 태그를 다시 쓰면 이미지를 이미 받아 둔 노드에서 옛 바이너리가 뜨고, 새 객체를 읽지 못합니다.

```bash
make docker-push REGISTRY=<your-registry>/onp TAG=<new-tag>

helm uninstall onp -n onp-system --wait
kubectl -n onp-system get pods   # 옛 ONP 파드가 없어야 합니다

helm install onp ./charts/onp -n onp-system --create-namespace -f onp-values.yaml --set-string image.tag=<new-tag>
```

`onp-values.yaml` 은 1에서 저장한 값입니다. `helm uninstall` 은 옛 CRD 와 객체를 남깁니다.

이 버전에서 바뀐 Helm 값:

- `wolAgent.listenAddr` 는 없어졌습니다. 지정했다면 지우고 `wolAgent.port` 만 씁니다.
- `namespace.create` 와 `namespace.podSecurityEnforce` 는 없어졌습니다. 네임스페이스는 `--create-namespace` 나 `kubectl create namespace` 로 만들고 PSA 라벨을 직접 답니다. `namespace.create: true` 였다면 `helm uninstall` 이나 Argo CD 의 prune 이 네임스페이스와 그 안의 Secret 까지 지웁니다. 먼저 백업합니다. Argo CD 는 리비전을 바꾸기 전에 자동 sync 를 끄고, 그 Namespace 에 `argocd.argoproj.io/sync-options: Prune=false` 어노테이션을 답니다. 이 어노테이션이 없으면 나중에 prune 을 켤 때 지워집니다.
- `controller.leaderElect` 의 기본값이 `true` 로 바뀌었습니다. `false` 로 지정했다면 그 줄을 지웁니다.
- `placement.tolerations` 의 기본값이 `operator: Exists` 에서 컨트롤 플레인 taint 2개로 바뀌었습니다. 항상 켜진 노드에 직접 단 taint 가 있으면 이 값에 더합니다.
- 차트가 모르는 키와 틀린 타입을 거부합니다(`values.schema.json`). 옛 값 파일에서 없어진 키와 오타를 지웁니다.

2에서 켜지 못한 노드에 ONP 의 cordon 이 남아 있으면, 옛 ONP 를 지운 뒤 표시의 이름을 바꿉니다. 새 ONP 가 깨울 때 cordon 을 풉니다.

```bash
kubectl get nodes -o json \
  | jq -r '.items[] | select(.metadata.annotations["onp.io/cordoned-by-onp"] != null) | .metadata.name' \
  | while read -r node; do
      kubectl annotate node "$node" onp.zzzinho.github.io/cordoned-by-onp=true onp.io/cordoned-by-onp-
    done
```

`nodeRetention: Delete` 풀에서 켜지 못한 노드는 Node 가 없습니다. 필요하면 새 Machine 에 `onp.zzzinho.github.io/wake-now=true` 를 달아 한 번 깨웁니다.

**5. 새 객체를 만듭니다.** NodePool 을 먼저 만듭니다. 풀의 template 은 Machine 이 `Ready` 가 될 때 Node 에 붙습니다. Git 에 둔 매니페스트도 이때 반영합니다. `consolidateAfter` 가 2에서 지우기 전의 값인지 확인합니다. 비어 있으면 자동 scale-down 이 돌지 않습니다.

```bash
kubectl apply --dry-run=server -f onp-new-nodepools.json -f onp-new-machines.json
kubectl apply -f onp-new-nodepools.json
kubectl apply -f onp-new-machines.json
kubectl get machines.onp.zzzinho.github.io
```

Node 가 Ready 면 새 Machine 은 전원 명령 없이 `Ready` 가 됩니다. Ready 가 아니면 `Off` 로 시작합니다.

**6. 확인한 뒤 옛 것을 지웁니다.** 옛 CRD 를 지우면 옛 Machine·NodePool 도 모두 지워집니다. 워크로드의 `nodeSelector`·affinity 에 `onp.io/managed`, `onp.io/always-on` 이 있으면 새 이름으로 먼저 바꿉니다. 그러지 않으면 그 파드가 Pending 으로 남습니다. kubelet 의 `--node-labels` 에서도 옛 라벨을 뺍니다.

```bash
kubectl label node --all onp.io/always-on- onp.io/managed-
kubectl annotate node --all onp.io/do-not-disrupt- onp.io/cordoned-by-onp-
kubectl annotate pods -A --all onp.io/do-not-disrupt-
kubectl delete crd machines.onp.io nodepools.onp.io
kubectl -n onp-system delete lease onp-controller.onp.io --ignore-not-found
```

파드 템플릿의 옛 어노테이션도 지웁니다.

**Argo CD 로 배포했다면** 4의 `helm` 명령 대신 새 리비전을 새 이미지 태그와 함께 sync 합니다. NodePool 이 Git 에 있으면 2의 변경은 Git 의 옛 객체에서 합니다. 새 Machine·NodePool 은 이 sync 에 넣지 않고, 옛 ONP 파드가 모두 사라진 뒤 5에서 더합니다. 옛 CRD 는 0.8.2 부터 `Prune=false` 라 남습니다. 그 전 버전에서는 prune 이 옛 CRD 와 객체를 지울 수 있으니 prune 을 끄고 sync 합니다. 옛 객체를 다른 Application 이 관리하면 prune 될 수 있으니 1의 백업을 먼저 합니다.

#### 0.9.0 이하에서 올릴 때: drain 이 내리는 파드

- 자동 scale-down 은 파드를 evict 하지 않습니다. 0.9.0 까지는 빈 노드를 고른 뒤 cordon 이 자리 잡기 전에 붙은 파드를 evict 하고 노드를 껐습니다. 이제는 `ScaleDownAborted` Event 를 남기고 `Ready` 로 돌아갑니다.
- `drain.force` 가 아니면 수동 drain 도 컨트롤러가 없는 파드를 evict 하지 않습니다. 그런 파드가 있는 노드는 꺼지지 않고 drain timeout 뒤 `Ready` 로 돌아갑니다. 전처럼 끄려면 그 파드를 먼저 지우거나 `drain.force: true` 로 둡니다.

## 관측성

컨트롤러는 `:8080/metrics` 로 Prometheus 메트릭을 노출합니다.

| 메트릭 | 종류 | 설명 |
|---|---|---|
| `onp_nodes_total{pool,state}` | gauge | 풀·상태별 Machine 수 |
| `onp_scale_up_latency_seconds` | histogram | power-on 부터 Node Ready 까지 걸린 시간 |
| `onp_power_on_total{provider,result}` | counter | power-on 명령 수 (`result`: `success`, `error`) |
| `onp_drain_failure_total{reason}` | counter | 실패한 drain·power-off 수 (`reason`: `drain_timeout`, `shutdown_timeout`) |
| `onp_pending_unschedulable` | gauge | 노드를 기다리는 unschedulable 파드 수 |

진행 과정은 Event 로 따라갈 수 있습니다.

```bash
kubectl describe machine worker-1
kubectl get events --field-selector involvedObject.kind=Machine
```

주요 Event reason: `ScaleUp`, `ScaleUpBlocked`, `ScaleUpFutile`, `NoFittingMachine`, `Waking`, `PowerOnFailed`, `PowerOnTimeout`, `Adopted`, `Ready`, `Uncordoned`, `ScaleDown`, `ScaleDownBlocked`, `ScaleDownAborted`, `Draining`, `DrainSucceeded`, `DrainTimeout`, `DrainRefused`, `PoweringOff`, `PowerOffSkipped`, `PowerOffFailed`, `PoweredOff`, `NodeLost`, `BootTimeout`, `TemplateRejected`, `ShutdownTimeout`, `NodeDeleted`, `NodeRetained`, `NodeDeleteFailed`, `CapacityDrift`, `DuplicateNode`, `PoolConflict`, `ReservedLabel`, `InvalidSelector`. 풀 크기가 바뀔 때 나는 정보성 `Membership` 만 뺐습니다. 이 목록이 코드와 맞는지는 `scripts/check-event-reasons.sh` 로 확인합니다.

컨트롤러가 다시 확인할 때마다 같은 조건을 찾는 Event(`PowerOnFailed`, `ScaleUpBlocked`, `ScaleUpFutile`, `NoFittingMachine`, `ScaleDownBlocked`, `NodeRetained`, `NodeDeleteFailed`, `DuplicateNode`, `PoolConflict`, `ReservedLabel`, `Failed` 뒤의 `TemplateRejected`)는 처음과 메시지가 바뀔 때 곧바로 나고, 조건이 이어지는 동안에는 5분마다 다시 납니다. 그래서 Event 의 count 는 시도 횟수가 아닙니다. 시도 횟수는 로그와 `onp_power_on_total{result="error"}` 로 봅니다. kube-apiserver 의 `--event-ttl` 이 5분보다 짧은 클러스터에서는 다시 나기 직전에 그 Event 가 잠깐 사라질 수 있습니다.

## 트러블슈팅

- **노드가 깨어나지 않음**
  - 먼저 `kubectl describe pod <이름>` 으로 파드의 Event 를 봅니다. ONP 가 깨우지 않은 이유가 나옵니다.
    - `NoFittingMachine`: 이 파드를 위해 깨울 Machine 이 없습니다. Machine 마다 이유(부족한 자원, 맞지 않는 라벨·taint, 없는 PVC, 이미 켜져 있음, 꺼지는 중, `Failed`)를 다섯 대까지 적습니다.
    - `ScaleUpBlocked`: 맞는 Machine 이 있지만 풀이 `maxNodes` 에 닿았습니다.
    - `ScaleUpFutile`: 켠 노드가 비어 있었는데도 파드가 올라가지 않았고, 깨우거나 기다릴 다른 Machine 이 없습니다. 헛되이 켠 Machine 은 다시 깨우지 않을 시각을, 나머지 Machine 은 깨울 수 없는 이유를 적습니다. 헛되이 켠 Machine 부터 합쳐서 다섯 대까지입니다. 파드의 `FailedScheduling` Event 에서 원인(바인딩되지 않은 PVC, topology spread, 파드 간 affinity 등)을 찾아 고칩니다. 그 시각 전에 다시 깨우려면 파드를 다시 만들거나 Machine 에 `onp.zzzinho.github.io/wake-now` 를 답니다.
  - 파드에 ONP 의 Event 가 없으면 `kubectl get nodepools,machines --show-labels` 를 봅니다. 다음 경우에는 파드에 Event 를 남기지 않습니다.
    - NodePool 이나 Machine 이 없거나, 어느 풀의 `machineSelector` 도 Machine 의 라벨과 맞지 않습니다. selector 자체가 잘못됐으면 NodePool 에 `InvalidSelector` Event 가 있습니다.
    - 맞는 Machine 이 있는 풀이 `cooldown.scaleUp` 을 기다립니다. `kubectl get nodepool <이름> -o jsonpath='{.status.lastScaleUpTime} {.spec.cooldown.scaleUp}'` 의 시각에 cooldown 을 더한 때까지 그 풀의 Machine 을 깨우지 않습니다.
    - 맞는 Machine 이 다른 파드 때문에 이미 켜지는 중이거나 `Ready` 가 된 지 2분이 안 됐습니다.
  - wake 요청 자체가 실패하면(wol-agent 에 닿지 않음, 토큰 불일치 등) Machine 은 `Off` 에 머물고 `PowerOnFailed` Event 가 납니다. 컨트롤러가 15초마다 다시 시도하고(같은 에러의 `PowerOnFailed` 는 5분마다 납니다), 이번 깨우기의 첫 실패부터 `controller.powerOnRetryTimeout`(기본 30분)이 지나도 실패하면 `Failed`(reason `PowerOnTimeout`)로 옮기고 wake-now 를 지웁니다. 마지막 에러는 `PowerOnSucceeded` condition 메시지에 남습니다.
  - NIC 의 WoL 이 켜져 있는지 확인합니다(`ethtool <nic> | grep Wake-on` 이 `g`). 이 설정은 재부팅 뒤 풀릴 수 있으니 호스트에서 영속화하세요.
  - wol-agent 가 뜬 노드와 대상 노드가 같은 L2 세그먼트인지 확인합니다.
  - 일부 NIC(예: Realtek RTL8125B)은 오래 꺼져 있으면 매직 패킷에 응답하지 않는 것이 관측됐습니다. NIC·펌웨어 특성이라 ONP 가 고칠 수 없고, ONP 는 boot timeout 뒤 `Failed` 로 처리합니다.
  - 노드가 ICMP 를 막아도 상관없습니다. ONP 는 ping 이 아니라 Node Ready 로 판단합니다.
- **깨운 노드에 파드가 스케줄되지 않음**
  - 파드가 요구하는 라벨이 Node 에 있는지 확인합니다. ONP 는 `template.labels`·`Machine.spec.labels` 에 선언한 라벨만 붙이고, 손으로 단 라벨은 지우지 않습니다.
  - cordon 이 남아 있다면 누가 건 것인지 봅니다. ONP 는 자기가 건 cordon(`onp.zzzinho.github.io/cordoned-by-onp` 어노테이션)만 풉니다.
- **`CapacityDrift` 경고**: `Machine.spec.capacity` 가 Node 가 보고하는 allocatable 과 다르다는 뜻입니다. ONP 는 고치지 않으니 `kubectl get node <이름> -o jsonpath='{.status.allocatable}'` 를 보고 spec 을 맞춥니다.
  - cpu·memory 같은 기본 자원은 깨운 노드가 Ready 가 될 때 비교합니다. memory 는 같은 기기에서도 부팅마다 몇 Ki 씩 달라 1Mi 차이까지는 경고하지 않습니다.
  - `nvidia.com/gpu` 같은 확장 자원은 노드가 `Draining` 으로 들어갈 때 비교합니다. device plugin 은 Node 가 Ready 가 된 뒤에 등록하기 때문입니다. 이 경고는 노드가 켜져 있던 동안 장치가 끝내 잡히지 않았거나 개수가 다르다는 뜻입니다. fit 은 선언한 확장 자원을 그대로 믿으므로, 그 Machine 이 쓸 수 없는 장치를 요구하는 파드 때문에 깨워질 수 있습니다. 그 파드가 올라가지 않으면 `ScaleUpFutile` 규칙이 깨우는 간격을 늘립니다.
- **자동 scale-down 이 일어나지 않음**
  - `disruption.consolidationPolicy: WhenEmpty` 와 `consolidateAfter` 가 둘 다 설정돼 있는지 확인합니다.
  - `minNodes` 나 `maxConcurrent` 에 걸리면 `ScaleDownBlocked` Event 에 이유가 나옵니다. `onp.zzzinho.github.io/always-on`, `onp.zzzinho.github.io/do-not-disrupt`, `cooldown.scaleDown` 은 Event 없이 막습니다.
  - 끄려던 노드에 파드가 붙으면 `ScaleDownAborted` Event 를 남기고 `Ready` 로 돌아갑니다. 실패가 아니므로 `onp_drain_failure_total` 로 세지 않습니다. 노드가 다시 `consolidateAfter` 동안 비어 있으면 끕니다.
  - 빈 노드에 cordon 을 걸지 못해도(admission webhook 이 Node 수정을 거부하는 경우 등) `ScaleDownAborted` 가 나고, 메시지에 `not cordoned` 가 나옵니다. 거부된 이유는 컨트롤러 로그의 `cordon node` 에러에 있습니다. 원인을 고칠 때까지 `consolidateAfter` 와 `cooldown.scaleDown` 간격으로 되풀이합니다.
- **shutdown-agent 가 뜨지 않음**: 노드에 `onp.zzzinho.github.io/managed=true` 가 있는지, 네임스페이스가 privileged 파드를 허용하는지 확인합니다.
- **Machine 이 `Failed`**: `kubectl describe machine <이름>` 의 `Ready` condition 에서 reason 을 보고 원인을 고칩니다. status 는 손으로 고치지 않습니다.

  | reason | ONP 가 스스로 하는 일 | 확인할 것 |
  |---|---|---|
  | `BootTimeout`, `PowerOnTimeout` | Node 가 늦게라도 Ready 가 되면(손으로 켠 경우 포함) `Ready` 로 옮깁니다. 계속 꺼져 있으면 `Failed` 에 남고, 스스로 다시 깨우지 않습니다. | 위 "노드가 깨어나지 않음" |
  | `TemplateRejected` | 1분마다 template 을 다시 적용하고, 받아들여지면 `Ready` 로 옮깁니다. Node 가 꺼지면 `Off` 로 옮깁니다. | Event 메시지에 나온 `template.labels`·`template.taints`·`Machine.spec.labels` 값 |
  | `ShutdownTimeout` | Node 가 이 실패 뒤에 NotReady 로 바뀌면 `Off` 로 옮깁니다. 그 밖에는 기다립니다. 켜진 채 네트워크만 끊긴 노드일 수 있기 때문입니다. | shutdown-agent 가 그 노드에 떠 있는지, 호스트가 실제로 켜져 있는지 |

  원인을 고쳤으면 어느 reason 이든 `onp.zzzinho.github.io/wake-now` 로 다시 깨웁니다. Node 가 Ready 면 그대로 `Ready` 로 편입하고, 아니면 전원을 켭니다. ONP 가 건 cordon 은 `Ready` 가 될 때 풀고, 운영자가 건 cordon 은 그대로 둡니다.

  ```bash
  kubectl annotate machine worker-1 onp.zzzinho.github.io/wake-now=true
  ```

  `Failed` 인 Machine 에 단 `onp.zzzinho.github.io/drain-now` 는 `DrainRefused` Event 를 남기고 지웁니다.

  `BootTimeout`·`PowerOnTimeout` 으로 `Failed` 가 된 Machine 은 `bootTimeout` 동안만 `maxNodes` 자리를 잡습니다. 그 뒤에 노드가 올라오면(손으로 켠 경우 포함) 그 사이 깨운 다른 Machine 과 합쳐 `maxNodes` 를 넘을 수 있고, ONP 는 상한을 넘겼다는 이유로 노드를 끄지 않습니다. 손으로 켜거나 `wake-now` 를 달기 전에 풀에 켜진 노드 수를 확인합니다.
- **`DrainTimeout` Event 가 남**: drain 이 `drain.timeoutSeconds` 안에 끝나지 않아 노드를 끄지 않고 `Ready` 로 되돌렸습니다. Event 와 `DrainSucceeded` condition 의 메시지에 노드에 남은 파드가 세 개까지 이유와 함께 나옵니다. 컨트롤러가 없는 파드와 `onp.zzzinho.github.io/do-not-disrupt` 파드가 먼저 나오고, evict 가 허용되지 않은 파드(PodDisruptionBudget 을 확인), 아직 종료 중인 파드가 뒤를 잇습니다. 앞의 둘은 파드를 지우거나 `drain.force` 로 내립니다. 파드가 남아 있는 동안 자동 scale-down 은 이 노드를 다시 고르지 않습니다.

- **업그레이드 뒤 새 CRD 필드가 보이지 않음**: [업그레이드](#업그레이드) 참고. `kubectl explain` 결과가 낡았다면 `~/.kube/cache` 를 지우고 다시 확인합니다.

## 한계와 범위

ONP 가 하지 않는 것:

- OS·kubelet 설치, PXE, cloud-init, 새 노드의 클러스터 join
- 노드 헬스 체크와 자가 치유
- 파드 스케줄링 자체(kube-scheduler 의 일)
- 사용률 기반 consolidation·bin-packing(`WhenUnderutilized` 는 없음)
- 멀티 클러스터

현재 한계:

- 전원 켜기는 Wake-on-LAN 만 구현돼 있습니다. IPMI·Redfish 는 `PowerProvider` 인터페이스 자리만 있고 구현이 없습니다. 전원 끄기는 항상 shutdown-agent 를 거칩니다.
- 깨우기에 실패한 Machine 을 자동으로 다시 깨우지 않습니다. 늦게라도 Node 가 Ready 가 되지 않으면 `onp.zzzinho.github.io/wake-now` 로 다시 깨웁니다.
- 파드가 올라가지 않은 노드의 기록은 파드마다 따로 둡니다. 올라가지 못하는 파드가 서로 다른 때에 생기면 파드마다 노드를 따로 깨웁니다. CronJob 이 만드는 파드도 그렇습니다.
- WoL 은 응답이 없는 프로토콜이라, 노드가 켜지지 않은 이유(패킷 미도달, BIOS 설정, 부팅 실패)를 ONP 가 구분하지 못합니다.

## 프로젝트 상태

API 는 `v1alpha1` 이며 호환되지 않는 변경이 있을 수 있습니다. Phase 1(WoL wake, 자동 scale-up, 안전한 scale-down, 운영 폴리시, Helm 차트)이 구현돼 있고, 실제 물리 노드로 구성한 microk8s 클러스터에서 wake 부터 파드 스케줄, drain, 전원 차단까지 검증했습니다. 버전별 변경과 검증 기록, 이후 계획은 [`ROADMAP.md`](ROADMAP.md) 에 있습니다.

## 문서

- [`docs/DESIGN.md`](docs/DESIGN.md): 설계 문서. 목표, 트레이드오프, 상태 머신, 실패 모드
- [`docs/e2e/`](docs/e2e/README.md): 실클러스터 검증 시나리오
- [`ROADMAP.md`](ROADMAP.md): 마일스톤, 버전별 변경, 검증 기록
- [`config/samples/`](config/samples/): 예시 `NodePool`·`Machine`

## 기여

이슈와 PR 을 환영합니다. 동작을 바꾸는 변경은 먼저 이슈로 의도를 나눠 주세요.

```bash
make build      # go build ./... (모든 패키지 컴파일 확인, 바이너리는 남기지 않음)
make test       # 단위 테스트
make vet
make fmt
make generate   # API 타입을 바꿨다면 DeepCopy 재생성
make manifests  # CRD·RBAC 재생성
```

빌드·테스트, 생성물 갱신, 커밋 관례(DCO 서명), PR 흐름은 [`CONTRIBUTING.md`](CONTRIBUTING.md) 에 정리돼 있습니다. 보안 취약점은 [`SECURITY.md`](SECURITY.md) 의 절차로 알려 주세요.

## 라이선스

[Apache License 2.0](LICENSE)
