# ONP — On-Prem Node Provisioner

[English](DESIGN.en.md)

> 한 줄 요약: Pending 파드의 요구사항을 보고, 적합한 on-prem 물리 노드를 Wake-on-LAN으로 깨우고, 비면 안전하게 drain 후 전원을 끄는 Kubernetes 컨트롤러. 전원 제어는 pluggable.

상태: Draft
대상 독자: 오픈소스 사용자 / 컨트리뷰터
범위: Phase 1 (MVP)

---

## 1. Context and Scope

### 배경: on-prem에서의 노드 스케일링

Kubernetes 클러스터의 노드 수를 워크로드에 맞게 조절하는 일은 클라우드에서는 잘 풀린 문제다. AWS/GCP/Azure에는 [Cluster Autoscaler (CA)](https://github.com/kubernetes/autoscaler)와 [Karpenter](https://karpenter.sh/)가 있고, 두 도구 모두 "필요하면 새 VM을 만들고, 안 쓰면 지운다"는 전제 위에 만들어졌다.

on-prem 환경에서는 이 전제가 깨진다. 물리 노드는 **만들고 지우는 자원이 아니라, 켜고 끄는 자원**이다. 하드웨어 대수는 고정되어 있고, 비용은 "켜져 있는 시간"에 비례한다 (전력, 냉각, 소음, 그리고 홈랩이라면 가족의 불만). 그래서 on-prem 노드 스케일링의 본질은 다음 둘로 좁혀진다:

1. 어떤 워크로드가 들어왔을 때 **어느 노드를 깨워야 하는가**
2. 노드가 비었을 때 **언제, 어떻게 안전하게 끄는가**

OS 설치, 이미지 굽기, 클러스터 join 같은 "노드를 만드는" 문제는 ONP의 관심사가 아니다. 그 부분은 운영자가 이미 한 번 해두었다고 가정한다.

### 기존 솔루션 풍경

- **Cluster Autoscaler (CA)**: 클라우드 nodeGroup (ASG, MIG 등) 위에서 동작. on-prem용 어댑터는 거의 없고, 있어도 "VM 풀" 추상화를 강제한다. 물리 노드의 켜고/끄기 모델과 맞지 않는다.
- **Karpenter**: pending 파드의 실제 요구사항(리소스, nodeSelector, tolerations, affinity)을 보고 적합한 인스턴스 타입을 선택해 프로비저닝하는 workload-aware autoscaler. 단, 구현은 클라우드 provider API에 강하게 결합되어 있다.

### ONP의 자리

위 두 도구는 cloud 의 ephemeral 노드 모델("만들고 지운다")을 전제한다. ONP는 그 두 도구에서 검증된 패턴 — workload-aware 결정, 선언적 CRD — 을 on-prem 물리 노드 환경으로 옮기고, on-prem 특유의 요구인 **전원 제어**를 일급 인터페이스로 끌어들인다.

|                | 워크로드 인지        | 선언적 모델 (CRD) | 전원 plugin | 대상 환경 |
| -------------- | -------------------- | ----------------- | ----------- | --------- |
| CA             | O (nodeGroup 단위)   | -                 | -           | 클라우드  |
| Karpenter      | O (pod 단위)         | O                 | -           | 클라우드  |
| **ONP**        | O (pod 단위)         | O                 | O (일급)    | on-prem   |

핵심 차별점은 셋이다:

1. **Workload-aware, proactive**: pending 파드의 spec을 직접 보고 "이 파드에 맞는 노드"를 깨운다. 노드 사용률이 임계치를 넘기를 기다리지 않는다.
2. **선언적 CRD 모델**: `NodePool`로 정책을, `Machine`으로 개별 물리 노드를 표현한다. 정적 config 파일이 아니라 Kubernetes 객체로 관리한다.
3. **Power Provider plugin 일급화**: 전원 제어는 인터페이스 뒤에 숨긴다. Phase 1은 WoL만 구현하지만, IPMI/Redfish/스크립트 등 다른 백엔드를 같은 모양으로 끼울 수 있도록 설계 시점부터 분리한다.

### 작동 모델 (요약)

```mermaid
flowchart TD
    Pod[Pending Pod] -->|watches| Ctrl["ONP Controller<br/>(control plane)"]
    Ctrl -->|"select Machine,<br/>PowerOn"| PP["Power Provider<br/>(WoL / IPMI / ...)"]
    PP -->|"magic packet /<br/>IPMI cmd"| Node["Physical Node<br/>(already joined)<br/>wakes up → kubelet Ready"]
```

스케일 다운은 반대 방향이다. 노드가 비면 컨트롤러가 cordon → drain → `state=ShuttingDown` 으로 표시하고, 해당 노드에 상주하는 shutdown-agent가 `systemctl poweroff` 한다.

### 이 문서의 스코프

이 문서는 **Phase 1 (MVP)** 의 설계 결정을 다룬다. Phase 1의 경계는:

- **단일 클러스터**, 단일 컨트롤 플레인에서 동작
- **WoL 전원 provider 하나**만 구현 (인터페이스는 일반화)
- **Machine은 운영자가 직접 등록** (자동 흡수 없음)
- **단순 fit 기반 노드 선택** (배치 bin-packing 없음)
- **`WhenEmpty` consolidation 정책만** (`WhenUnderutilized` 없음)
- **NodePool은 여러 개 허용** (라벨 셀렉터로 Machine 묶음)

Phase 1에서 의도적으로 다루지 않는 항목 — IPMI/Redfish provider 구현, consolidation, OS/kubelet 프로비저닝, 멀티 클러스터 등 — 은 Section 2의 Non-Goals와 Section 3 말미의 Future Work에서 분명히 한다.

## 2. Goals and Non-Goals

### Goals

- **Workload-aware proactive wake-up**: Pending 파드의 spec(리소스 request, `nodeSelector`, `tolerations`, required `nodeAffinity`)을 직접 보고, 그 파드를 받을 수 있는 물리 노드를 골라 깨운다. 사용률 메트릭이 임계치를 넘기를 기다리지 않는다.
- **안전한 스케일 다운**: 노드가 비어 있고 `consolidateAfter` 동안 유지되면 cordon → drain → 전원 off 순서로 줄인다. PDB(`PodDisruptionBudget`)를 존중하고, drain이 막히면 멈춘다.
- **선언적 CRD 모델**: 노드 풀의 정책은 `NodePool` 로, 개별 물리 노드의 신원/전원 메타데이터는 `Machine` 으로 표현한다. 정적 config 파일이 아니라 Kubernetes 객체로 관리한다.
- **Pluggable Power Provider**: 전원 제어는 `PowerProvider` 인터페이스 뒤에 숨긴다. Phase 1은 WoL 구현 하나만 싣지만, IPMI/Redfish/스크립트 등 다른 백엔드를 같은 모양으로 끼울 수 있다.
- **운영 안전장치**: NodePool 단위 `minNodes` 하한 / `maxConcurrent` 동시 drain 상한, Node/Pod 단위 `onp.zzzinho.github.io/do-not-disrupt` opt-out, `cooldown.scaleDown`, drain `timeoutSeconds` 설정 가능. 기본값은 모두 "보수적으로 안전한 쪽".
- **표준 관측성**: `/metrics` 엔드포인트로 Prometheus 호환 메트릭(스케일 결정, 노드 상태 전이, drain 결과 등)을 노출한다.

### Non-Goals

- **OS/kubelet 설치, 노드 이미지 관리, PXE/cloud-init.**
  **이유**: 운영자가 한 번 해두는 일회성 작업이다. ONP는 "이미 클러스터에 join된 노드의 전원만 다룬다"는 가정 위에서 동작한다.
- **신규 노드의 cluster join.**
  **이유**: 처음 join하는 흐름은 부트스트랩/시크릿/네트워크 정책과 얽혀 도구 하나가 책임질 수 있는 범위를 넘는다. ONP는 단순 재기동만 책임진다.
- **노드 헬스 체크, 자가 치유, 하드웨어 진단.**
  **이유**: [Node Problem Detector](https://github.com/kubernetes/node-problem-detector) 등 기존 도구의 영역이다. ONP는 `Node.Status.Conditions` 의 `Ready` 신호만 신뢰한다.
- **파드 스케줄링 자체.**
  **이유**: kube-scheduler가 한다. ONP는 "이 노드를 깨우면 이 pending 파드가 스케줄될까?"를 내부 fit checker로 시뮬레이션할 뿐, 실제 바인딩에 관여하지 않는다.
- **Consolidation / bin-packing (Phase 1).**
  **이유**: Phase 1은 `WhenEmpty` 정책만 지원한다. 노드가 "덜 차 있다"는 이유로 워크로드를 재배치하는 `WhenUnderutilized` 는 안전성 검증 부담이 커서 Phase 2 이상으로 미룬다.
- **IPMI/Redfish provider의 실제 구현 (Phase 1).**
  **이유**: 인터페이스만 정의하고 검증한다. Phase 1에서 백엔드를 둘 이상 끌고 가면 인터페이스의 추상화 비용을 검증하기 전에 부채가 쌓인다.
- **멀티 클러스터, 멀티 테넌시.**
  **이유**: 단일 클러스터 단일 컨트롤러를 가정한다. 여러 클러스터에 걸친 노드 풀 공유는 권한 모델·리더 선출·전원 락의 복잡도를 한 단계 끌어올린다.
- **`--force` drain을 기본 동작으로.**
  **이유**: 기본값은 PDB와 graceful termination을 존중하고, 막히면 멈춘다. force 는 NodePool 단위 명시적 opt-in으로만 허용하고, force 도 PDB 는 존중한다. Eviction API 를 건너뛰는 옵션은 두지 않는다. "조용히 데이터를 잃는" 기본값은 만들지 않는다.

## 3. Design

### 3.1 Overview

ONP는 **세 개의 컴포넌트**로 쪼개진다. 한 개의 바이너리로 합치는 길도 있었지만, on-prem 환경의 두 가지 물리적 제약 — (a) WoL 매직 패킷은 L2 브로드캐스트라 컨트롤러 파드가 직접 송신하기 어렵다, (b) 노드 전원을 끄려면 누군가는 그 노드 위에서 명령을 실행해야 한다 — 때문에 자연스럽게 셋으로 나뉜다.

#### 컴포넌트

- **`onp-controller`** — Deployment, 기본 replica 하나, leader election 켜짐. 항상 켜진 노드에 배치한다 (`onp.zzzinho.github.io/always-on=true` nodeSelector). 모든 reconciliation 로직이 여기 모인다: `NodePool` / `Machine` watch, pending pod watch, fit 시뮬레이션(어떤 Machine을 깨우면 이 파드가 스케줄될까), drain orchestration, 상태 머신 전이. 외부 세계와의 부수 효과(전원 on/off)는 직접 하지 않고 두 agent에게 위임한다.

- **`onp-wol-agent`** — DaemonSet, `hostNetwork: true`. **항상 켜져 있는 노드(=컨트롤 플레인 또는 그에 준하는 노드)에만** 배치한다 (nodeSelector로 제한). 컨트롤러로부터 HTTP/JSON으로 "이 MAC 주소로 매직 패킷 보내" 요청을 받아, 호스트 네트워크 인터페이스에서 L2 브로드캐스트로 송신한다. 상태를 가지지 않는다 — 받은 요청을 그대로 패킷으로 변환할 뿐. (단일 one-shot 요청이라 gRPC 대신 표준 라이브러리 HTTP로 충분하다 — protoc 툴체인과 추가 의존성을 피한다. 전송은 `PowerProvider` 구현 내부에 숨겨져 추후 교체 가능.)

- **`onp-shutdown-agent`** — DaemonSet, `privileged: true`, 호스트 PID/네트워크 namespace 진입. **관리 대상 노드(=ONP가 켜고 끄는 노드)에만** 배치한다. 자기 호스트에 대응되는 `Machine` 객체를 watch하다가 `state == ShuttingDown` 이고 drain이 완료된 시점에 `systemctl poweroff` 를 실행한다. 컨트롤러가 SSH나 IPMI credential을 들고 다닐 필요가 없다.

#### 왜 세 개로 쪼갰는가

세 컴포넌트는 운영 복잡도(이미지 3개, RBAC 3개, 업그레이드 순서)를 늘린다. 그럼에도 쪼갠 이유는 각 분리가 **단일 문제 하나**를 푼다는 점이 명확하기 때문이다.

- **wol-agent 분리**: WoL 매직 패킷은 보통 같은 L2 세그먼트의 브로드캐스트로 전달된다. 컨트롤러 파드는 CNI overlay 안에서 동작하므로 호스트 NIC에서 직접 브로드캐스트를 쏘기 어렵다 (CNI/플러그인마다 다르게 동작하고, 종종 막힌다). `hostNetwork` daemonset이 가장 단순한 해법이다. 컨트롤러를 `hostNetwork` 로 돌리는 길도 있었지만, 그러면 컨트롤러 전체가 CNI를 우회하게 되어 reconciliation 로직과 네트워크 정책 모델이 어그러진다. **트레이드오프**: 송신 책임만 떼서 작은 daemonset으로 만드는 게 깨끗하다.

- **shutdown-agent 분리**: 노드를 끄는 방법은 SSH, IPMI, agent 셋 중 하나다. SSH는 컨트롤러에 키를 보관해야 하고(시크릿 표면 확장), IPMI는 BMC 자격 증명과 네트워크 도달성에 의존한다(홈랩/소규모 환경에서 종종 부재). **자기 노드에서 `systemctl poweroff` 하는 agent**가 가장 가정이 적다. Phase 1은 이 경로 하나만 깊이 다루고, IPMI/Redfish는 Power Provider 인터페이스의 또 다른 구현으로 미래에 끼운다 (켜기 경로). 끄기 경로는 일관되게 agent.

- **반대 트레이드오프**: 세 컴포넌트는 분명히 한 개보다 무겁다. 하지만 위 두 제약(L2 브로드캐스트 송신, 노드 위 전원 명령)을 우회하는 다른 길은 모두 컨트롤러에 더 많은 권한과 시크릿을 모은다 — 보안 표면이 더 나빠진다. 셋은 이 제약 아래에서의 **최소 분할**이다.

#### 컴포넌트 다이어그램

```mermaid
flowchart LR
    Pod[Pending Pod]

    subgraph CP["컨트롤 플레인 노드 (always on)"]
        Ctrl["onp-controller<br/>(Deployment)"]
        WoL["onp-wol-agent<br/>(DaemonSet, hostNetwork)"]
    end

    subgraph MN["관리 대상 노드 (ONP가 켜고 끄는 노드)"]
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

점선은 watch, 굵은 화살표는 물리적 부수 효과(패킷 송신, 전원 차단), 일반 화살표는 API 호출이다. 컨트롤러는 노드와 직접 말하지 않는다 — 깨우기는 wol-agent에, 끄기는 shutdown-agent에 위임한다. 두 agent는 어느 쪽도 상태를 가지지 않으며, 권위 있는 상태는 항상 Kubernetes API 위의 `Machine` 객체에 있다.

### 3.2 API Sketch

ONP는 두 개의 CRD를 도입한다: `NodePool` (정책)과 `Machine` (개별 물리 노드의 신원/전원 메타데이터). 아래는 **디자인 결정과 직접 얽힌 필드만** 추린 sketch다. 전체 스키마(검증 룰, 기본값, optional/required 표시 등)는 별도 reference doc에서 다룬다.

API 그룹과 라벨·어노테이션 접두사는 `onp.zzzinho.github.io` 다. 공개한 뒤에는 바꾸기 어려운 이름이라, 남이 등록한 도메인과 겹치지 않게 프로젝트가 실제로 소유한 GitHub Pages 도메인을 쓴다.

#### `NodePool` (sketch)

```yaml
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: NodePool
spec:
  minNodes: 1                       # scale-down 하한 (이 수를 채우려고 켜지는 않음)
  maxNodes: 8                       # 깨워둘 수 있는 최대 노드 수 (상한)

  machineSelector:                  # 이 풀에 속하는 Machine을 라벨로 묶음
    matchLabels:
      onp.zzzinho.github.io/pool: gpu

  template:                         # 깨어났을 때 Node에 부여될 라벨/테인트 힌트
    labels: { ... }
    taints: [ ... ]

  disruption:
    consolidationPolicy: WhenEmpty  # Phase 1은 이것 하나
    consolidateAfter: 10m           # 빈 상태가 얼마나 유지돼야 끌지
    maxConcurrent: 1                # 풀당 동시에 내릴 수 있는 노드 수 (안전장치)

  cooldown:
    scaleUp: 1m                     # wake 결정 사이 쿨다운
    scaleDown: 5m

  drain:
    timeoutSeconds: 300
    force: false                    # 기본 false. 명시적 opt-in.

  nodeRetention: Retain             # Retain(기본) | Delete — ONP 가 끈 뒤 Node 객체를 지울지 (0.8.0)
```

#### `Machine` (sketch)

```yaml
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: Machine
metadata:
  name: node-a01                    # = Node 이름 (Phase 1)
  labels:
    onp.zzzinho.github.io/pool: gpu
spec:
  nodeName: node-a01                # Phase 1은 metadata.name과 같음. 불변 (CEL)

  capacity:                         # 꺼져 있을 때의 fit 계산용 (source of truth)
    cpu: "16"
    memory: 64Gi
    nvidia.com/gpu: "1"

  labels: { ... }                   # NodePool.template과 합쳐져 Node에 적용

  power:
    provider: wol                   # discriminated union by provider
    wol:
      macAddress: "aa:bb:cc:dd:ee:ff"
      broadcastAddress: "192.168.1.255"

  shutdown:
    provider: agent                 # Phase 1은 agent 하나

status:
  state: Off                        # Off | Booting | Ready | Draining | ShuttingDown | Failed
  lastNode: { ... }                 # nodeRetention: Delete 로 지운 Node 의 스냅샷 (fit 용, 0.8.0)
  conditions:                       # 표준 컨디션 패턴
    - type: PowerOnSucceeded
      status: "True"
      lastTransitionTime: ...
```

#### 핵심 트레이드오프

**`capacity` 를 spec에 두는 것.** 가장 자연스러운 자리는 `status` 다 — 실제 capacity는 노드가 켜진 뒤 kubelet이 보고하는 값이다. 그러나 ONP의 핵심 결정(fit check)은 **노드가 꺼진 상태에서** 일어난다. 꺼진 노드에서 status는 stale 하거나 비어 있다. 그래서 spec에 두고 **운영자가 정확히 적는 것**을 source of truth로 삼는다. 비용은 명백하다: 사람이 잘못 적으면 컨트롤러가 잘못된 fit 결정을 내린다. 이를 보완하려고 노드가 켜져 있을 때 `Node.Status.Allocatable` 과 비교해 어긋나면 Warning Event(`CapacityDrift`)로 경고한다 (자동 수정은 하지 않는다 — 운영자의 의도일 수 있으므로). 매번 나는 경고는 진짜 불일치까지 무시하게 만들므로, 자원마다 값이 의미 있는 때 한 번 비교한다(0.8.6). kubelet 이 직접 보고하는 기본 자원(cpu·memory 등)은 Ready 가 될 때, 선언된 확장 자원(`nvidia.com/gpu`)은 `Ready → Draining` 때다. device plugin 은 Node 가 Ready 가 된 뒤에 등록하므로(실기 부팅 4번 모두 30~90초 뒤) Ready 순간의 확장 자원은 늘 0 이거나 없다. drain 이 시작될 때는 노드가 켜져 있던 동안 등록할 시간이 있었으므로, 그때도 없거나 다르면 진짜 차이다. memory 는 같은 기기·같은 커널에서도 부팅마다 몇 Ki 씩 달라(16128660Ki~16128672Ki) 1Mi 차이까지는 같다고 본다. 비율이 아닌 고정값이라 큰 노드에서도 kubelet 예약 변경 같은 실제 변화를 덮지 않는다. 나머지 자원은 정확히 비교한다.

다만 꺼진 노드도 기본값(`nodeRetention: Retain`)에서는 **Node 객체가 남는다**. 그래서 fit 은 spec 만이 아니라 그 객체에서 남는 사실을 함께 쓴다(0.7.0). 라벨(`kubernetes.io/os`·`arch`, GFD/NFD 라벨)과 운영자가 건 cordon·taint 는 부팅 뒤에도 그대로라 가상 노드에 옮긴다(`node.kubernetes.io/*` 수명주기 taint, 부팅하면 풀리는 `node.cilium.io/agent-not-ready`, ONP 자신의 cordon 은 뺀다). 용량은 기본 자원(cpu·memory 등)만 spec 과 마지막 보고 allocatable 중 작은 값을 쓴다 — 선언된 확장 자원(`nvidia.com/gpu`)은 device plugin 이 등록 전·종료 직후 0 을 보고할 수 있어 상한을 걸지 않는다. spec 에 없는 자원은 Node 값을 쓰고, 노드에 배정된 채 남은 파드(DaemonSet 등)의 요청량을 뺀다. 파드가 마운트한 PV 의 node affinity 도 판정에 넣는다.

`nodeRetention: Delete` 인 풀에서는 꺼진 노드의 Node 객체가 없다(0.8.0). 이때는 지우기 직전에 남긴 `Machine.status.lastNode` 스냅샷(라벨, 수명주기 taint 를 뺀 taint, allocatable, DaemonSet 요청량)이 Node 자리에 들어가 위 규칙을 그대로 탄다 — 별도 경로를 두지 않아 template·Machine 라벨이 이기고 확장 자원에 상한이 없는 규칙이 같다. 실제 Node 가 있으면 항상 실제 Node 가 이긴다. 스냅샷은 fit 에만 쓰고 Node 에 되돌려 쓰지 않는다: kubelet·NFD·gpu-operator 가 다시 쓰는 라벨을 ONP 가 쓰면 소유가 꼬이고, 운영자가 손으로 단 라벨은 재등록 뒤 돌아오지 않거나(다른 주체가 다른 값으로 덮어쓰기도 한다) 하므로, 운영자 소유 라벨은 `Machine.spec.labels`·pool template 에 선언해 ONP 가 Ready 때 붙이게 한다.

**검증은 CRD 스키마로 하고 admission webhook 은 쓰지 않는다.** 잘못 적은 값이 `kubectl apply` 를 통과하면 켜기 실패나 컨트롤러 오류로 한참 뒤에 드러난다(예: `5 minutes` 는 `NodePool` 목록 전체의 디코딩을 깨뜨린다). 그래서 형식이 틀린 duration·MAC·broadcast 주소, 음수 capacity, `minNodes` > `maxNodes`, 빈 `nodeName`, `wol` 블록 없는 `wol` provider 를 스키마(`Pattern`·`Minimum`·CEL `XValidation`)로 거부한다. webhook 은 인증서와 배포물(서버, `ValidatingWebhookConfiguration`, 그 서버가 죽으면 모든 적용이 막히는 장애 지점)이 늘어 이 규모에 맞지 않고, 스키마 규칙은 API 서버가 직접 평가해 추가 장애 지점이 없다. 대가는 두 객체를 함께 봐야 하는 검증을 못 한다는 것이다. 한 Machine 이 두 풀에 걸치는 `PoolConflict` 는 계속 컨트롤러가 Event 로 알린다. 이미 저장된 객체가 새 규칙을 어길 때의 동작(Kubernetes 1.30 이상은 값이 그대로면 통과시키고, 1.29 이하는 갱신을 거부한다)은 README 업그레이드 절에 있다. v1.0 뒤에는 검증을 조이는 것이 호환성을 깨는 변경이라 그 전에 넣었다.

**`Machine.name = Node.name`.** 두 이름을 분리하면 노드 교체(같은 자리의 다른 하드웨어)를 깔끔하게 표현할 수 있다는 장점이 있다. 하지만 Phase 1에서는 두 이름의 일대일 매핑이 디버깅 단순함을 훨씬 크게 사 준다 — `kubectl get machine node-a01` 과 `kubectl get node node-a01` 이 같은 노드를 가리킨다. 노드 교체는 Machine 객체를 삭제·재생성하는 흐름으로 처리하고, 분리 가능성은 Phase 2 이상에서 다시 본다.

**`machineSelector` (label) vs `ownerReference`.** ownerReference는 풀과 머신의 강결합을 표현하기 좋지만, ONP의 운영 모델은 "운영자가 Machine을 먼저 등록하고, 나중에 NodePool이 라벨로 묶는다"이다. ownerRef는 등록 순서에 종속되고, Machine을 풀에서 잠시 빼거나 옮기는 일이 라벨 한 줄 수정이 아니라 객체 수정이 된다. Kubernetes 관례(예: `Service` → `Pod` 라벨 셀렉터)와도 결을 같이 한다. **반대 트레이드오프**: 한 Machine이 두 NodePool에 동시에 매칭될 수 있다 — 이 경우 컨트롤러는 충돌을 감지해 `PoolConflict` Event로 알리고, 어느 한 풀을 고르지 않는다. 자동 scale-up·scale-down 후보에서 빠지고, 수동 drain은 매칭된 풀들의 가장 보수적인 정책(force 없음, 가장 짧은 timeout)을 쓰며, Ready 때는 풀 template 없이 Machine 자체 라벨만 Node에 붙는다.

### 3.3 Key Workflows

스케일 업과 스케일 다운은 ONP의 두 핵심 워크플로다. 두 흐름 모두 **`Machine.status.state` 를 단일 진실의 원천**으로 삼는 상태 머신 위에서 돈다 — 컨트롤러와 shutdown-agent 사이의 조율을 RPC choreography가 아니라 CRD watch로 한다. wol-agent 는 상태 없이 HTTP 요청 하나를 처리할 뿐이다.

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
    Ctrl->>Ctrl: fit-check (off Machines 중 후보 선정)
    Ctrl->>Ctrl: maxNodes / cooldown 체크
    Ctrl->>API: 후보의 풀·멤버 재확인 후 maxNodes / cooldown 재판정 (캐시 우회)
    Ctrl->>WoL: HTTP WakeRequest(mac, broadcastAddr)
    WoL->>OS: magic packet (L2 broadcast)
    WoL-->>Ctrl: 요청 수락
    Ctrl->>API: Machine.status.state = Booting
    OS->>Kub: boot → kubelet start
    Kub->>API: Node register / Ready
    API-->>Ctrl: Node Ready event
    Ctrl->>API: Machine.status.state = Ready
    Sched->>API: bind Pod → Node
```

boot timeout (컨트롤러 플래그 `--boot-timeout`, 기본 10분) 내에 Node Ready 가 관찰되지 않으면 컨트롤러는 `Machine.status.state = Failed` 로 옮기고 Event를 발생시킨다. 풀 단위가 아니라 컨트롤러 전역 설정인 이유는, 부트 SLA 가 워크로드 정책(`NodePool`)이 아니라 하드웨어·BIOS·네트워크 특성에 달려 있어 배포 단위로 한 번 정하는 게 자연스럽기 때문이다. Booting 동안에는 `BootStartTime` 뒤 폴링 간격(15초)이 지난 시점부터 Booting reconcile 이 돌 때마다 `PowerOn` 을 재전송한다. 재전송하는 이유는 `Off` 진입(Node NotReady)이 kubelet 이 멈추는 시점이라 OS 종료 완료보다 앞서고, 그 직후 보낸 첫 매직 패킷은 버려질 수 있기 때문이다(켜진 보드에 power-on 은 no-op 이라 반복해도 안전). 재전송 판정은 마지막으로 보낸 시각을 보지 않는다. reconcile 은 15초 requeue 뿐 아니라 Machine 과 Node 의 이벤트로도 돌고(두 watch 모두 predicate 가 없다), 그래서 kubelet 이 Node 를 등록하는 순간에는 명령이 수십 ms 간격으로 두세 번 나간다. 2026-12-13 의 실기 wake 세 번에서 간격은 15.0초, 13.6초, 14.0초, 2.8초, 27~50ms 였고 wake 한 번에 4~5번 나갔다. WoL 에서는 해가 없다(상태 전이·Event·재시도 한도·boot timeout 은 그대로이며, `onp_power_on_total` 만 보낸 명령 수만큼 오른다). BMC 기반 provider 는 다르다. 호출이 초 단위로 걸리고 Machine 컨트롤러의 worker 가 하나라 다른 Machine 의 reconcile 이 늦어지며, 이미 켜진 시스템에 켜기 명령을 받으면 오류로 답하는 BMC 가 있을 수 있다(추정, 확인하지 않았다). 그래서 BMC provider 를 넣기 전에 재전송을 마지막 전송 시각 기준으로 제한한다(ROADMAP Phase 2). 재전송이 `Failed` 직전까지 이어지므로, 마지막 패킷을 늦게 받았거나 POST 가 긴 호스트는 `Failed` 뒤에 올라올 수 있다. 그래서 `Failed` 가 된 시각부터 boot timeout 동안은 그 Machine 이 `maxNodes` 자리를 잡는다(0.8.4). 규칙과 한계는 아래 power-on 에러와 같다. 그 뒤의 규칙은 아래 "`Failed` 에서 나가는 길" 에 있다.

power-on 요청 자체가 에러면(wol-agent 다운, 토큰 불일치, agent 의 송신 실패, Machine 에 `power.wol` 없음, 0.8.4 부터는 컨트롤러에 등록되지 않았거나 `CanPowerOn` 이 false 인 provider) Booting 으로 가지 않고 `Off` 에서 15초마다 다시 시도한다. 이 깨우기는 `maxNodes` 자리를 계속 잡는다: agent 가 살아나면 켜질 노드라, 자리에서 빼고 다른 Machine 을 깨우면 상한을 넘을 수 있다. 대신 이번 깨우기의 첫 실패부터 `--power-on-retry-timeout`(기본 30분)이 지나도 실패하면 `Failed`(reason `PowerOnTimeout`)로 옮기고 wake-now 를 지운다(0.8.3). 다만 자리는 바로 풀지 않는다. 응답이 에러여도 패킷은 나갔을 수 있고(agent 가 보낸 뒤 요청이 timeout), 사람이 직접 켰을 수도 있어서, 이때 풀면 다른 Machine 을 깨운 뒤 늦게 올라온 노드와 합쳐 상한을 넘는다. 그래서 `Failed` 가 된 시각(Ready condition 의 `lastTransitionTime`)부터 boot timeout 동안은 Node 가 NotReady 여도 자리로 세고, 막힌 파드는 그 창이 끝나는 시각에 다시 판단한다. 창이 지나면 기존 규칙대로 Node 가 Ready 일 때만 센다. 그래서 켜기가 계속 실패하는 Machine 대신 다른 Machine 이 깨워지기까지 최대 한도 + boot timeout(기본 40분)이 걸린다. boot timeout 으로 `Failed` 가 된 Machine 도 같은 창으로 자리를 잡는다(0.8.4). 그래서 Booting 이 된 때부터 다른 Machine 이 깨워지기까지 boot timeout 두 번(기본 20분)이 걸리고, 켜기가 한도 직전까지 실패하다 받아들여졌는데 Ready 가 안 되면 최대 한도 + boot timeout 두 번(기본 50분)이 걸린다. 창이 지난 뒤에 올라오는 노드는 막지 못한다. 그 노드는 `Ready` 로 편입되고, 그 사이 깨운 Machine 과 합쳐 상한을 하나 넘긴다. ONP 는 상한을 넘겼다는 이유로 노드를 끄지 않으므로, 둘 중 하나가 비어 scale-down 될 때까지 넘친 채로 남는다. 창을 무기한으로 두지 않은 것은 정말 죽은 Machine 하나가 풀의 scale-up 을 영원히 막기 때문이다. 그래서 마지막 power-on 뒤 boot timeout 이 지나서 올라오는 노드와 창이 지난 뒤 사람이 켠 노드는 받아들인 위험으로 둔다. 기준 시각은 `PowerOnSucceeded=False`(reason `PowerOnFailed`)의 `lastTransitionTime` 이다. 새 status 필드를 두지 않으려고 condition 을 썼고, 대신 성공(True)·한도 초과(reason `PowerOnTimeout`)·wake-now 철회·Node Ready·`Off` 진입(NodeLost, 전원 끔)에서 이 실패 기록을 닫아 이전 깨우기의 실패가 다음 깨우기의 한도에 섞이지 않게 한다. 한도를 boot timeout 보다 길게 둔 것은 `Failed` 가 된 Machine 을 ONP 가 다시 깨우지 않으므로, agent 롤링·재시작 같은 일시 장애를 사람이 풀 일로 만들지 않기 위해서다.

**헛된 깨우기.** fit 은 kube-scheduler 가 보는 조건을 다 보지 않으므로(바인딩되지 않은 immediate PVC, topology spread, 파드 간 affinity) 켠 노드에 파드가 올라가지 않을 수 있다. 그대로 두면 빈 노드가 꺼진 뒤 같은 파드가 다시 켜는 일이 끝없이 되풀이된다. ONP 는 그 조건들을 하나씩 흉내 내지 않고 결과를 본다. 파드가 기다리던 노드가 그 파드에게 2분(readySettle) 동안 열려 있었는데도 파드가 그대로 pending 이면 헛된 깨우기다. 열려 있다는 것은 노드가 Ready 이고, fit 으로는 파드가 들어가고, 다른 워크로드가 없다는 뜻이다. 그때부터 1시간 동안 그 파드를 위해서는 그 Machine 을 깨우지 않고, 다시 헛되면 두 배씩 24시간까지 늘린다. 나머지 Machine 은 그대로 후보다. fit 이 보지 않는 조건은 노드마다 다를 수 있어서, 파드의 깨우기를 모두 멈추면 다른 노드에는 올라갈 수 있는 파드가 그 노드를 얻지 못한다. 시간이 지난 Machine 은 후보로 돌아오지만 헛된 적이 없는 후보보다 나중에 고른다. `maxNodes` 나 cooldown 때문에 다른 후보가 그 시간보다 오래 막히면, best-fit 이 헛됐던 Machine 만 되풀이해 고르기 때문이다. 깨우지 않기로 한 Machine 이 다른 파드 때문에 켜져도 이 파드는 그것을 기다리지 않고 다시 세지도 않는다. 깨울 후보, 진행 중인 깨우기, cooldown 이나 `maxNodes` 가 풀리기를 기다리는 후보가 모두 없으면 `ScaleUpFutile` Event 로 헛됐던 Machine 과 시각을 알리고, 나머지 Machine 을 깨울 수 없는 이유도 함께 적는다. 그동안에도 60초마다 다시 보므로, 새로 추가되거나 막 꺼진 Machine 은 곧 후보가 된다. 어디에도 올라가지 못하는 파드가 노드를 헛되이 켜는 횟수는 Machine 수에 비례한다. 다른 워크로드가 그 노드를 쓰지 않거나 `consolidateAfter` 가 2분 이상이면, 첫 24시간에 Machine 마다 많아야 다섯 번이다. 같은 깨우기를 함께 기다린 파드(한 Deployment 의 복제본들)도 각자 같은 판정을 받으므로 파드 수만큼 되풀이하지 않는다. 노드에 다른 워크로드가 보이면 2분을 처음부터 다시 잰다. 그 워크로드가 파드를 막고 있었을 수 있고(anti-affinity 복제본), 그것이 끝나면 파드가 올라갈 수 있기 때문이다. drain 이 멈춰 `Ready` 로 돌아온 노드도 그때부터 다시 잰다. drain 동안에는 cordon 때문에 파드가 올라갈 수 없었다. `consolidateAfter` 가 짧으면 컨트롤러가 파드를 다시 보기 전에 노드가 꺼지므로, 그때는 drain 이 시작된 시각까지 잰다. 그 시간이 2분이 안 되면 다음 깨우기에 더한다. 그러지 않으면 켤 때마다 짧은 파드가 먼저 도는 노드는 2분을 한 번도 채우지 못해 되풀이해 켜진다. 부팅에 실패했거나 유실된 노드의 시간은 세지 않는다. 기록은 컨트롤러 메모리에 파드와 Machine 마다 두고, 파드가 배정되거나 사라지면, 또는 Machine 이 어느 풀에도 없으면 지운다. CRD 에 두지 않은 것은 잃어도 재시작 뒤 파드와 Machine 마다 깨우기가 한 번 더 드는 데 그치기 때문이다. 받아들인 한계는 셋이다. 첫째, 정착 시간보다 늦게 준비되는 노드(느린 device plugin, 오래 걸리는 볼륨 프로비저닝)도 헛되다고 판정하고 다음 Machine 을 깨운다. 노드가 켜져 있는 동안 파드가 올라가면 기록이 지워진다. 둘째, 기록이 파드 단위라, 올라가지 못하는 파드가 서로 다른 때에 생기면 파드마다 따로 깨운다(CronJob 포함). 셋째, 켤 때마다 다른 워크로드가 노드를 쓰고 끝나자마자 노드가 꺼지면(`consolidateAfter` 가 0 에 가까울 때) 열려 있던 시간이 조금씩만 쌓여, 헛되다고 판정하기까지 여러 번 켠다. 파드가 쓰는 PVC 가 아예 없으면 깨우기 전에 알 수 있으므로 어떤 노드도 맞지 않는 것으로 본다.

**Cordon 수명주기 (scale-down ↔ scale-up 연결).** scale-down 이 cordon 한 노드는 `Draining → ShuttingDown → Off` 내내 cordon 된 채로 전원이 꺼지고, 이후 scale-up 으로 다시 깨어나 `Ready` 가 될 때 컨트롤러가 자동으로 uncordon 한다. Phase 1 노드는 long-lived 라 같은 Node 객체가 재사용되므로, cordon 을 안 풀면 깨운 노드가 `unschedulable` 로 남아 정작 깨운 원인이 된 pending 파드를 못 받는다. 운영자가 손으로 cordon 한 노드까지 풀어버리지 않도록, ONP 는 자기가 cordon 할 때 Node 에 `onp.zzzinho.github.io/cordoned-by-onp` 마커를 달고 wake 시 **마커가 있는 노드만** uncordon 한다 (drain timeout 경로의 uncordon 도 같은 마커를 지운다). 클라우드 오토스케일러가 노드를 통째로 버리고 새로 만드는 것과 달리, on-prem 의 "같은 노드를 껐다 켠다" 모델에서 생기는 고유한 수명주기다. `nodeRetention: Delete` 인 풀은 꺼질 때 Node 객체가 지워지므로 깨어난 노드는 kubelet 이 새로 등록한 Node 이고, 풀어야 할 cordon 도 마커도 없다.

#### Scale-down

```mermaid
sequenceDiagram
    autonumber
    participant Ctrl as onp-controller
    participant API as Kubernetes API
    participant Shut as onp-shutdown-agent
    participant OS as Node OS

    Ctrl->>Ctrl: Node Ready 이고 Ready 후 2분(readySettle) 지남 확인
    Ctrl->>Ctrl: empty Node 감지 (DaemonSet/static pod 제외)
    Ctrl->>Ctrl: consolidateAfter 경과 확인
    Ctrl->>API: 풀·멤버·Node 재확인 (캐시 우회)
    Ctrl->>Ctrl: minNodes(Node Ready 인 멤버만) / maxConcurrent / do-not-disrupt 체크
    Ctrl->>API: Machine.status.state = Draining
    Ctrl->>API: cordon Node
    Ctrl->>Ctrl: drain 시작부터 한 폴링(10초) 대기 (scheduler 가 cordon 을 반영하도록, 미리 cordon 된 노드도)
    opt 운영자가 요청한 drain (drain-now=true)
        Ctrl->>API: Eviction API (PDB 존중)
    end

    alt drain 완료
        Ctrl->>API: 노드의 파드 재확인 (캐시 우회)
        Ctrl->>API: Machine.status.state = ShuttingDown
        API-->>Shut: watch event
        Shut->>OS: systemctl poweroff (회차당 한 번)
        OS-->>API: Node NotReady
        API-->>Ctrl: Node NotReady event
        Ctrl->>API: Machine.status.state = Off (NotReady 전이가 요청 이후일 때만)
        opt nodeRetention: Delete (운영자 신호 없음)
            Ctrl->>API: Machine.status.lastNode = Node 스냅샷
            Ctrl->>API: delete Node (UID·resourceVersion precondition)
            API-->>API: PodGC 가 남은 DaemonSet 파드 정리
        end
    else 자동 scale-down 인데 노드에 파드가 보임
        Ctrl->>API: uncordon Node (ONP 가 건 cordon 만)
        Ctrl->>API: Machine.status.state = Ready + ScaleDownAborted Event
    else drain timeout (force=false 기본)
        Ctrl->>API: uncordon Node (ONP 가 건 cordon 만)
        Ctrl->>API: Machine.status.state = Ready + Event
    end
```

#### 핵심 트레이드오프

**CRD를 상태 머신의 source of truth로.** 대안은 컨트롤러 ↔ shutdown-agent 사이의 직접 RPC(예: 컨트롤러가 agent에게 "이제 꺼" 호출)였다. RPC choreography는 한 흐름을 코드 한 곳에서 따라가기 쉽다는 장점이 있지만, 컨트롤러가 재시작되면 in-flight 호출의 상태가 휘발된다. CRD 기반은 컨트롤러가 언제 죽었다 깨어나도 `Machine.status` 만 보고 같은 자리에서 reconcile 을 이어갈 수 있다 (idempotent). shutdown-agent와의 통신을 별도 채널 없이 watch 하나로 끝낼 수 있다는 부수 효과도 크다. **비용**: CRD update 한 번 더 들어가는 latency, 그리고 상태 전이가 코드 한 줄이 아니라 reconcile 두 번에 걸쳐 일어나 인과 추적이 살짝 간접적이라는 점.

**Drain 실패의 기본 동작.** 세 선택지가 있었다: (a) force 로 밀어버린다, (b) 멈춘다, (c) 설정 가능하게 둔다. (c)를 골랐고 기본값은 (b). 디자인 doc의 Non-Goals에 적은 원칙 — "조용히 데이터를 잃는 기본값은 만들지 않는다" — 의 직접 적용이다. force 는 NodePool 단위 `drain.force: true` 로 명시적 opt-in 해야 켜진다. 멈춘 drain 은 `Ready` 로 되돌린다. 아무것도 끄지 않았고 노드는 계속 파드를 돌리므로 모호한 것이 없다(0.8.6 까지는 `Failed` 로 옮겨 사람이 풀어야 했다). 이 결정의 비용은 노드가 켜진 채로 남는다는 점이고, 운영자는 `DrainTimeout` Event 와 메트릭을 보고 막는 파드를 정리한다. 막는 파드가 남아 있으면 노드가 비지 않으므로 자동 scale-down 은 같은 drain 을 되풀이하지 않는다. 다만 빈 노드에 cordon 을 걸지 못하면(예: admission webhook 이 거부) 자동 scale-down 은 10초 뒤 `ScaleDownAborted` 로 멈추고, `consolidateAfter` 와 `cooldown.scaleDown` 간격으로 되풀이된다.

**자동 scale-down 은 evict 하지 않는다.** `WhenEmpty` 는 빈 노드만 끈다는 약속이다. 빈 노드를 고른 뒤 cordon 이 스케줄러에 반영되기까지 파드가 붙을 수 있는데, 0.9.0 까지는 이 drain 이 수동 drain 과 구분되지 않아 그 파드를 evict 하고 노드를 껐다. 이제 자동으로 시작한 drain 은 workload 파드가 보이면 cordon 을 풀고 `Ready` 로 돌아간다. 빈 노드 타이머도 지우므로 다시 `consolidateAfter` 동안 비어 있어야 끈다. drain timeout 이나 실패 메트릭으로는 세지 않는다. 누가 요청했는지는 두 자리에 남는다. `Ready` 에서는 `onp.zzzinho.github.io/drain-now` 의 값(운영자는 `true`, ONP 는 `when-empty`)이고, `Draining` 에서는 `DrainSucceeded` condition(status `Unknown`)의 reason(`RequestedByOperator`, `RequestedByScaleDown`)이다. reason 은 `Draining` 전이와 같은 쓰기에 들어가므로 컨트롤러가 어느 쓰기 사이에서 재시작해도 남는다. evict 는 `RequestedByOperator` 일 때만 하고, 기록이 없으면 하지 않는다. status 를 손으로 고친 Machine 이 그렇다. 진행 중인 자동 drain 에 운영자가 `drain-now=true` 를 달면 reason 을 바꿔 운영자의 drain 으로 이어 간다. **대안**: 새 status 필드는 CRD 를 함께 갱신해야 하는데, Helm 은 CRD 를 갱신하지 않으므로 빠뜨리면 API 서버가 그 필드를 조용히 버려 수동 drain 이 evict 하지 못한다. 어노테이션을 drain 이 끝날 때까지 남겨 두는 방법은 0.9.0 이 미처 지우지 못한 `true` 와 운영자의 `true` 를 구분하지 못했다. 이 결정을 할 때는 API 그룹이 0.9.0 과 같았다. **비용**: 컨트롤러가 자기가 쓴 condition 의 reason 을 읽어 판단한다. `Ready` condition 의 reason 도 이미 그렇게 쓴다(`PoweredOff`, `Failed` 의 이유).

**꺼진 노드의 Node 객체: 남길까, 지울까 (0.8.0).** Phase 1 은 Node 를 NotReady 로 남겼다 — 같은 객체에 운영자 cordon·라벨·taint 가 붙어 있고, fit 이 그 사실을 읽을 수 있기 때문이다. 대신 꺼진 노드와 그 DaemonSet 파드가 `NotReady`·`Running` 으로 굳어 `kubectl` 에 남는다. EKS 노드 그룹처럼 "꺼지면 사라지는" 모습을 원하는 풀을 위해 NodePool `nodeRetention: Delete` 를 additive enum 으로 두고 기본은 `Retain` 으로 했다: Node 를 지우면 그 위의 운영자 신호가 함께 사라지므로, 조용히 잃는 기본값이 되지 않도록 opt-in 이다. 지우는 것은 **ONP 가 직접 끈 경우**(Ready reason `PoweredOff`)뿐이다. 외부 손실(`NodeLost`)로 Off 가 된 노드는 연결만 끊긴 채 켜져 있을 수 있는데, 그 Node 를 지우면 PodGC 가 아직 도는 파드를 강제 삭제해 다른 노드에 같은 파드가 뜨고(split-brain), 실행 중인 kubelet 은 지워진 Node 를 다시 만들지 않는다. 같은 이유로 `Failed` 인 Machine 의 Node 도, 거기서 `NodeLost` 로 Off 가 된 Node 도 지우지 않는다. ONP 가 끈 뒤라도 사람이 호스트를 다시 켰을 수 있다: 컨트롤러는 Off 확정 시각을 `status.powerOffTime` 에 남기고, 그 뒤에 만들어졌거나(재등록) 그 뒤의 kubelet heartbeat 가 있는 Node 는 지우지 않는다 — 막 등록돼 아직 Ready 가 아닌 Node 를 지우면 실행 중인 kubelet 이 다시 등록하지 않기 때문이다. 이 Node 는 곧 Ready 가 돼 adopt 되므로 경고하지 않는다. 기준을 condition 의 `lastTransitionTime` 이 아닌 별도 필드로 둔 것은, 그 값이 condition status 가 바뀔 때만 움직이기 때문이다. Off 확정은 Node NotReady 를 본 뒤라 kubelet 의 마지막 상태 갱신보다 늦다(실측: 마지막 heartbeat 뒤 약 40초에 node controller 가 Unknown 으로 바꿈). heartbeat 는 kubelet 시계, 기준은 컨트롤러 시계다. kubelet 시계가 빠르면 지우지 않는 쪽으로 틀린다. 느리면 반대다: 다시 켠 호스트의 새 heartbeat 가 기준보다 앞선 시각으로 찍혀, Ready 가 되기 전 몇 초 동안 그 Node 를 지울 수 있다. 시계가 꺼져 있던 시간보다 더 늦어야 생기므로 받아들인 위험으로 둔다. 운영자 신호(ONP 마커 없는 cordon, `do-not-disrupt`, `always-on`)가 있는 Node 는 지우지 않고 `NodeRetained` Event 로 알린다. 삭제는 `reconcileOff` 의 첫 단계, 전원 켜기보다 먼저 일어나고(켠 뒤라면 새 kubelet 이 쓰는 Node 를 지울 수 있다), 관찰한 객체만 지우도록 UID·resourceVersion precondition 을 단다. 스냅샷을 status 에 저장한 뒤에만 지우고, 삭제 자체가 실패하면 `NodeDeleteFailed` 로 알린 채 Node 를 남겨(= Retain) wake 를 막지 않는다. 다만 resourceVersion 충돌(Conflict)은 실패로 치지 않는다: node controller 가 Off 확정과 같은 순간 Node 를 NotReady 로 갱신해 실클러스터에서는 거의 매번 한 번 충돌하므로(0.8.0 실측), 경고 없이 1초 뒤 다시 판정·삭제한다(0.8.1). 이때도 같은 reconcile 의 wake 는 그대로 진행한다. 실측(2026-12-05, microk8s): Node 삭제 약 40초 뒤 PodGC 가 파드 정리, 약 4분 뒤 calico 가 IP 블록 회수, 부팅 때 kubelet 이 새 UID 로 재등록(wake 33초 그대로), NFD·GPU 라벨은 Ready 뒤 33~64초에 복원. **비용**: 운영자 소유 라벨을 Machine·template 에 옮겨 적어야 하고, 스냅샷은 마지막으로 끈 시점의 사실이라 그 뒤 바뀐 하드웨어는 다음 부팅 전까지 fit 에 반영되지 않는다.

**WoL 송신 후 성공 판정.** WoL 매직 패킷은 ack 가 없다 — 패킷이 NIC 에 도달했는지, 도달했는데 BIOS 가 무시했는지, 부팅 중간에 멈췄는지 구분할 수 없다. 그래서 ONP 는 송신 자체의 성공이 아니라 **Node Ready 신호**를 성공의 정의로 삼는다. `bootTimeout` 내 Ready 가 안 오면 Failed 이고, 그 뒤에라도 Ready 가 오면 그 신호를 따라 `Ready` 로 옮긴다. 이 모델은 IPMI/Redfish provider 가 들어와도 그대로 쓰인다 — 전원 명령의 ack 가 있더라도 노드가 실제로 join 했다는 보장은 결국 Node Ready 뿐이다.

#### `Failed` 에서 나가는 길

`Failed` 는 대부분 ONP 가 호스트의 상태를 알 수 없다는 뜻이다. 깨웠는데 Node 가 올라오지 않았거나, 껐는데 내려가는 것을 보지 못했다. 나머지 하나는 Node 가 올라왔지만 template 을 거절한 경우다. 0.8.6 까지는 종착 상태라 운영자가 `Machine.status` 를 손으로 고쳐야 했다. 지금은 `Ready=False` condition 의 reason 과 Node 가 답을 준다. 새 status 필드나 어노테이션은 없다.

```mermaid
stateDiagram-v2
  state "Failed: BootTimeout, PowerOnTimeout" as Wake
  state "Failed: TemplateRejected" as Tmpl
  state "Failed: ShutdownTimeout" as Shut
  Wake --> Ready: Node Ready, template 적용됨
  Tmpl --> Ready: template 적용됨 (1분마다 재시도)
  Tmpl --> Off: Node NotReady (NodeLost, 유예 1분)
  Shut --> Off: 실패 뒤에 Node NotReady (NodeLost, 유예 1분)
  Wake --> Off: 운영자의 wake-now
  Tmpl --> Off: 운영자의 wake-now
  Shut --> Off: 운영자의 wake-now
```

- **`wake-now` 는 모든 `Failed` 를 푼다.** `Off` 로 옮기고 어노테이션은 남겨, 이미 있는 `Off` 경로가 켜진 Node 를 편입하거나 전원을 켠다. `Failed` 에 들어갈 때는 status 를 먼저 쓰고 남은 `wake-now` 를 지운다. 순서가 반대면 그 사이에 `wake-now` 없는 `Off` 가 되어 `maxNodes` 자리를 잃고, 다른 Machine 이 깨어날 수 있다. 대가로 지우기에 실패하면 남은 것을 운영자의 요청으로 읽어 한 번 더 깨운다(켜져 있는 노드는 편입하고 ONP 의 cordon 을 푼다). 자리는 그동안 계속 잡는다. `drain-now` 는 `DrainRefused` 로 알리고 지운다.
- **`ShutdownTimeout` 은 실패 뒤에 바뀐 NotReady 만 믿는다.** 그 전부터 NotReady 였던 노드는 켜진 채 단절됐을 수 있다. 실패 뒤에 내려간 노드도 `NodeLost` 로 기록하므로 `nodeRetention: Delete` 풀에서 Node 객체를 지우지 않는다.
- **깨우기에 실패한 Machine 은 Node 가 Ready 가 되거나 운영자가 `wake-now` 를 달 때까지 `Failed` 다.** scale-up 의 후보는 `Off` 인 Machine 뿐이다. `wake-now` 가 달린 `Failed` 는 깨우는 중으로 보고 `maxNodes` 에 센다.
- **`Failed` 를 떠나는 쓰기는 낡은 캐시에 진다.** `Status().Update` 를 그대로 쓰고 Conflict 를 재시도로 덮지 않는다. 캐시가 뒤처졌으면 새 상태를 보고 다시 판정한다.

버린 대안:

- **일정 시간이 지나면 `Failed` → `Off`.** 시간은 호스트가 꺼졌다는 증거가 아니다. 시뮬레이션에서 돌고 있는 노드의 Node 객체를 지웠고 `maxNodes` 를 넘겼다.
- **복구용 새 어노테이션.** `wake-now` 와 뜻이 겹친다. 둘 다 "이 노드를 다시 쓰겠다" 이고, 켜진 노드를 편입하는 일은 `Off` 경로가 이미 한다.
- **scale-up 이 실패한 Machine 을 자동으로 다시 깨운다.** 후보 순서, 동시 재시도 제한, `cooldown.scaleUp` 과 얽히고, 재시도가 cooldown 을 시작시켜 건강한 Machine 을 깨우는 일을 늦춘다. 실패가 잦다는 근거가 생기면 다시 본다.

### 3.4 Pluggability

전원 제어는 `PowerProvider` 인터페이스 뒤에 숨긴다. Phase 1은 WoL 구현 하나만 싣지만, 인터페이스 모양은 IPMI/Redfish/스크립트가 들어올 자리를 처음부터 비워둔다.

#### 인터페이스 (개념)

```
PowerProvider:
    Name() string
    PowerOn(ctx, Machine) error
    PowerOff(ctx, Machine) error
    PowerStatus(ctx, Machine) (State, error)
    Capabilities() { CanPowerOn, CanPowerOff, CanQueryStatus }
```

호출 측은 메서드를 무조건 부르지 않는다. `provider.Capabilities().CanPowerOff` 같은 가드를 거쳐 분기한다. WoL provider는 `{CanPowerOn: true, CanPowerOff: false, CanQueryStatus: false}` 를 반환하고, `PowerOff` / `PowerStatus` 는 호출되지 않는다 (호출되면 명시적 `ErrUnsupported`).

#### 핵심 트레이드오프

**Symmetric interface + Capabilities 패턴 vs 각 capability 별 interface 분할.** 대안은 `PowerOn`, `PowerOff`, `PowerStatus` 를 세 인터페이스로 쪼개고 provider 가 필요한 것만 구현하는 모양이었다 (Go에서는 type assertion, 다른 언어에서는 mixin). 그러나 ONP의 호출 측은 항상 "이 머신의 전원을 켜라/꺼라"를 동적으로 판단한다 — 컴파일 타임에 어떤 인터페이스를 만족하는지가 아니라 런타임에 capability를 본다. 단일 인터페이스 + Capabilities 가 등록·검색·로깅 모두 단순하다. 인터페이스 폭이 작아서 쓰지 않는 메서드(WoL 은 `PowerOff`, `PowerStatus` 둘)를 들고 다니는 비용도 작다.

**WoL의 비대칭성을 인터페이스 차원에서 받아들임.** WoL은 정의상 `PowerOn` 만 가능하다 — PowerOff 도, PowerStatus 도 없다. 이 비대칭을 숨기려고 "fake PowerOff = 그냥 에러" 같은 구현을 강제하는 대신, **Capabilities 가 명시적으로 false 를 반환**하게 한다. 호출 측이 capability 를 보고 분기하는 모델이 정직하다.

**Shutdown-agent와 `provider.PowerOff` 의 역할 분담.** Phase 1은 **항상 shutdown-agent로 끈다** — `provider.PowerOff` 는 호출하지 않는다. 이유는 일관성: 어떤 provider 가 들어오든 끄는 방법이 한 가지면 운영자가 추론할 변수가 줄어든다. in-cluster 경로(`systemctl poweroff` via agent)는 OS 가 정상 작동 중이라는 가정 위에서 가장 안전하다. `provider.PowerOff` 는 비워두는 게 아니라, **노드가 무응답이라 in-cluster 경로로 끌 수 없을 때의 hard-cut** 시나리오(IPMI chassis power off 등)용으로 자리를 잡아둔다 — Phase 2 이상에서 fallback 으로 활성화.

**Provider config의 discriminated union.** `Machine.spec.power.provider: wol` + `power.wol: {...}` 모양. 새 provider 가 추가되어도 기존 Machine 객체에 영향이 없고, CRD validation 도 `provider` 값에 따라 oneOf 로 강제할 수 있다. 표준 Kubernetes convention (예: `Volume.spec` 의 source 분기) 과 결을 같이 한다.

**Capabilities 는 정적.** "런타임에 probing 해서 capability 를 자동 발견" 도 가능했다 (예: IPMI 서버에 query 보내 PowerStatus 지원 여부 확인). 정적으로 둔 이유는 단순함이 이기는 영역이라서다 — WoL이 갑자기 PowerOff 를 지원하게 되는 일은 없다. probing 의 복잡도(timeout, 캐시, 무효화)는 얻는 것에 비해 비싸다.

### 3.5 Future Work

Phase 1 이후 항목들의 **목록**이다. 각 항목의 설계는 그 시점에 별도 mini doc 으로 다룬다. 1.0 에 넣는 것은 [`ROADMAP.md`](../ROADMAP.md) 의 "v1.0" 절이 정한다.

**Phase 2 (운영성)**
- **배치 스케줄링 + bin-packing**: 여러 pending 파드를 한꺼번에 보고 최소 노드 집합을 깨움.
- **`WhenUnderutilized` consolidation**: 덜 차 있는 노드의 워크로드를 재배치하고 끔.
- **IPMI provider**: full bidirectional 제어 (PowerOn / PowerOff / PowerStatus 전부).
- **부트 실패 자동 재시도**: 실패가 잦다는 근거가 생기면. 지금은 운영자가 `wake-now` 로 다시 깨운다(3.3 "`Failed` 에서 나가는 길").
- **Dry-run 모드**: "이 결정을 내릴 뻔했다" 로그만, 실제 wake/shutdown 안 함.

**Phase 3 (확장)**
- **Redfish provider**: BMC 표준.
- **Script provider**: escape hatch (사용자 정의 셸 스크립트).
- **노드 OS 업데이트 윈도우**: 꺼진 노드를 주기적으로 깨워 패치 적용 후 다시 끔.
- **Multi-cluster** (선택): 여러 클러스터가 같은 물리 노드 풀을 공유.

Phase 1 설계의 **숨은 제약**은 이것이다: 위 항목들이 추가될 때 Phase 1의 핵심 인터페이스(`PowerProvider`, `NodePool` / `Machine` CRD 스키마)가 깨지지 않아야 한다. 예컨대 IPMI provider 추가는 `PowerProvider` 인터페이스의 새 구현체 등록만으로 끝나야 하고, `WhenUnderutilized` 추가는 `disruption.consolidationPolicy` enum 확장만으로 끝나야 한다. 깨질 것 같으면 Phase 1 단계에서 미리 조정하는 게 옳다 — 이 doc의 API sketch 가 그 검증의 출발점이다.

## 4. Alternatives Considered

ONP의 목표 — workload-aware proactive wake-up + 선언적 CRD + pluggable power provider, on-prem 물리 노드 대상 — 를 합리적으로 달성할 수 있었던 다른 설계 셋을 검토했다. 각 대안의 트레이드오프와 거절 이유를 짧게 정리한다.

### 4.1 Karpenter fork

[Karpenter](https://karpenter.sh/) 는 workload-aware + pluggable provider 패턴이 이미 정착한 autoscaler 다. NodePool/NodeClaim 추상화, fit 시뮬레이션, consolidation 정책까지 우리가 원하는 것의 상당 부분이 있다.

**트레이드오프**: Karpenter 의 추상화는 **클라우드의 ephemeral 노드 모델**에 깊이 맞춰져 있다. `NodeClaim` 은 인스턴스 타입 카탈로그에서 새 VM을 만드는 것을 전제로 하고, lifecycle 은 provision → register → drain → delete 이다. 물리 노드의 long-lived 모델로 옮기려면 — 같은 Machine 이 반복해서 `state=Off → Ready → Off` 를 오가는(기본값 `nodeRetention: Retain` 이면 같은 Node 객체도) — `NodeClaim` 의 ephemeral 가정 자체를 깨야 한다. 0.8.0 의 `nodeRetention: Delete` 는 Node 객체만 Karpenter 처럼 지우고 다시 등록받을 뿐, 하드웨어와 Machine 은 그대로 재사용한다. 거기에 instance type 카탈로그, spot/on-demand, provisioner 의 capacity-type 분기 등 우리에게 의미 없는 추상화가 코어에 박혀 있다. 뜯어내는 비용은 from-scratch 보다 크다고 판단했다. 한편 Karpenter 의 fit 시뮬레이션 알고리즘은 ONP 가 **참고는 하되 코드는 다시 쓴다** — 라이선스/호환성 부담이 없고, 우리가 다룰 케이스가 훨씬 작다.

### 4.2 Cluster API + custom infrastructure provider

[Cluster API (CAPI)](https://cluster-api.sigs.k8s.io/) 의 `Machine` / `MachineDeployment` 모델 위에 ONP 를 infrastructure provider 로 구현하는 길.

**트레이드오프**: CAPI 는 **머신 라이프사이클 전체**(provision → bootstrap → join → decommission)를 다루는 도구다. ONP 가 원하는 건 그 라이프사이클 중 마지막 단계 — "이미 join 된 머신의 전원만". CAPI infra provider 로 구현하면 provision / bootstrap / join 단계 대부분을 no-op 으로 채워야 하고, 그 추상화가 도리어 단순한 전원 관리를 가린다 — 운영자가 "왜 InfrastructureMachineTemplate 이 필요하지?" 같은 질문에 답해야 한다. 또 하나의 실용적 문제: **`Machine` CRD 이름 충돌**. CAPI 가 `cluster.x-k8s.io/Machine` 을 점유하고, ONP 가 `onp.zzzinho.github.io/Machine` 을 도입하면 두 객체가 같은 클러스터에 공존하며 운영자 혼동의 원인이 된다. Phase 2 에서 `PhysicalMachine` 등으로 rename 하는 옵션을 열어둔다 — 이 결정 자체가 alternatives 의 잔재다.

### 4.3 정적 스크립트 + cron

가장 단순한 대안: Prometheus 알람 + 셸 스크립트 + WoL/SSH. cron 으로 주기 실행.

**트레이드오프**: 시작 비용은 가장 낮다. 작은 홈랩에서는 실제로 잘 작동한다. 그러나 의미 있는 규모로 확장하는 순간 — 선언적 관리, PDB 존중, 동시성 제어, 리더 선출, 관측성, 안전한 drain — 이 모든 운영 안전장치를 셸에서 다시 만들어야 한다. 그 시점에는 결국 컨트롤러를 만들고 있게 된다. ONP 는 처음부터 이 안전장치들을 일급으로 다룬다.

## 5. Cross-cutting Concerns

### Security

세 컴포넌트는 각자 다른 권한 표면을 가진다. 권한은 모두 **그 컴포넌트가 자기 일을 하는 데 필요한 최소치**로 제한한다.

- **onp-shutdown-agent**: `privileged: true`, `hostPID` — `nsenter` 로 호스트 PID 1 의 namespace 에 진입해 호스트의 `systemctl poweroff` 를 실행하려면 필요하다. 블래스트 반경은 두 가지로 통제한다. (a) Pod Security Admission `privileged` 네임스페이스로 격리 — 다른 워크로드가 같은 PSA 레벨로 흘러들지 않도록. (b) RBAC 는 `Machine` 읽기와 Event 생성만. cluster-wide list/watch 권한은 갖되, agent 코드가 **자기 호스트(`spec.nodeName == $NODE_NAME`)에 해당하는 Machine 만** 처리하도록 필터링하고, 어떤 Machine 도 수정하지 않는다 (전원 차단은 로컬 명령이고, 상태 갱신은 컨트롤러 몫).
- **onp-wol-agent**: `hostNetwork: true`. HTTP 포트가 호스트 NIC 에 노출된다. `hostNetwork` 파드는 CNI 를 우회하므로 NetworkPolicy 로 보호되지 않는다 — 그래서 컨트롤러와 agent 가 **공유 bearer token** 으로 인증한다 (Helm 이 생성·persist 하는 Secret, 양쪽에 주입). 토큰 없는 요청은 `401` 로 거절하고, auth 가 켜져 있는데 토큰이 비어 있으면 agent 는 인증 없이 열지 않고 기동을 거부한다(`--require-token`). 토큰 앞뒤 공백은 양쪽에서 다듬고, 비교는 constant-time 이다. 페이로드는 `MaxBytesReader` 로 제한한다. agent 는 매직 패킷 송신 외에 아무 권한도 없어, 토큰이 새어도 블래스트 반경은 "임의 MAC 으로 wake 패킷 송신" 에 그친다.
- **onp-controller**: RBAC 최소화 — Pod read, Pod eviction, Node read·patch(cordon, 라벨, taint)·delete(`nodeRetention: Delete`), PV·PVC get(볼륨이 묶인 노드 판정), `NodePool` read, `Machine` read·patch, 둘의 status 갱신, Event 생성, Lease (leader election) read-write. Secret 접근은 Phase 1 에 없다 (WoL 은 자격 증명 불요).

**미래 provider 의 credentials**. IPMI / Redfish provider 가 들어오면 BMC 자격 증명이 필요해진다. 원칙은 **credentials 는 provider 코드 안에 머무름** — 컨트롤러 핵심은 credential 을 보지 않는다. 구체적으로는 provider 별로 `Secret` 참조를 `Machine.spec.power.<provider>` 에 두고, provider 구현이 자기 Secret 만 읽는 RBAC 로 분리한다 (Phase 2 설계 시 구체화).

### Observability

운영자가 ONP 의 행동을 외부에서 관찰할 수 있어야 한다. 세 채널로 노출한다.

**Metrics (`/metrics`, Prometheus 호환)**
- `onp_machines{pool, state}` — 풀별 상태별 Machine 수 (gauge, scrape 시점 collector). 각 풀은 6개 상태를 0 포함해 모두 내보내 "Ready 0대" 알람이 빈 결과가 되지 않는다. 풀에 속하지 않으면 `pool="<none>"`, 여러 풀에 매칭되면 `pool="<conflict>"`.
- `onp_scale_up_latency_seconds` — 전원 켜기 수락(`Booting`) → Node Ready 까지 (histogram).
- `onp_power_on_total{provider, result}` — 전원 켜기 명령 발행 카운터. (대칭인 `onp_power_off_total` 은 Phase 1 에 없다 — 끄기 경로가 `provider.PowerOff` 가 아니라 shutdown-agent 의 로컬 `poweroff` 라, agent 가 `PoweringOff` Event 를 발행한다. provider 기반 hard-cut 이 들어오는 Phase 2 에서 추가.)
- `onp_drain_failure_total{reason}` — drain/shutdown 이 깨끗이 끝나지 못한 횟수, 사유별 카운터 (`drain_timeout` | `shutdown_timeout`).
- `onp_pending_unschedulable` — 시스템이 인지한 큐잉된 파드 수 (gauge, scrape 시점 collector).

**Kubernetes Events**: `Machine` / `NodePool` / 관련 `Pod` 에 발생. 운영자가 `kubectl describe machine node-a01` 만으로도 흐름을 따라갈 수 있어야 한다.

같은 조건을 reconcile 마다 다시 찾는 Event 는 반복을 줄여서 낸다(0.8.6). 대상은 `PowerOnFailed`, `ScaleUpBlocked`, `ScaleUpFutile`, `NoFittingMachine`, `ScaleDownBlocked`, `NodeRetained`, `NodeDeleteFailed`, `DuplicateNode`, `PoolConflict`, `ReservedLabel`, 그리고 `Failed` 인 Machine 에 template 을 다시 적용할 때의 `TemplateRejected` 다. 처음과 메시지가 바뀔 때는 곧바로 내고, 같은 Event(객체, 종류, reason, 메시지)는 5분 안에 다시 내지 않는다. 이유는 client-go recorder 의 예산이다. 출처·객체·Event 종류마다 처음 25개를 보내고 그 뒤로는 5분에 1개만 보내며, reason 과 메시지를 가리지 않는다. 0.8.5 까지는 켜기가 실패하는 동안 15초마다 난 `PowerOnFailed` 가 약 6분에 그 Machine 의 Warning 예산을 다 써서, 30분 한도에서 `Failed` 로 옮길 때의 `PowerOnTimeout` 이 API 서버에 닿지 않았다. 반복을 예산이 차는 주기(5분)에 맞추면 이어지는 조건 하나가 쓰는 만큼 예산이 다시 차서, 뒤에 오는 종료 Event 와 바뀐 메시지가 남은 예산으로 나간다. 다시 낸 Event 는 API 서버에서 TTL(`--event-ttl`, 기본 1시간)을 새로 세므로 조건이 이어지는 동안 Event 가 남는다. 상태 전이를 알리는 Event 는 줄이지 않는다. 같은 전이가 두 번 있으면 두 번 남아야 흐름을 따라갈 수 있다. 그래서 Event 의 count 는 시도 횟수가 아니다. 시도마다의 기록은 로그, `onp_power_on_total`, condition 에 있다. 반복을 막는 기억은 컨트롤러 메모리에만 있어 재시작하면 첫 반복이 곧바로 나간다. client-go 예산도 재시작 때 새로 시작한다. 상태 판단은 이 기억을 읽지 않는다. **버린 대안**: 상관기의 spam key 에 reason·메시지를 넣는 설정은 deprecated 인 manager `EventBroadcaster` 옵션이 필요하고, 메시지가 매번 바뀌는 Event 는 예산 없이 나간다. recorder 전체를 감싸 모든 Event 의 반복을 줄이면 5분 안에 다시 일어난 전이(깨우기 → 끄기 → 깨우기)의 Event 가 사라진다. Event 마다 따로 판정을 두면 같은 문제가 다음 반복 Event 에서 다시 생긴다.

**Status Conditions**: `Machine.status.conditions` 에 표준 패턴. `PowerOnSucceeded`, `DrainSucceeded`, `Ready`. 각 condition 은 `lastTransitionTime` 과 `reason` 을 항상 가진다.

### Disruption Safety

스케일 다운은 데이터 손실 위험이 가장 큰 동작이다. 모든 안전장치는 한 자리에 모아둔다:

- **자동 scale-down 은 evict 하지 않음**: 빈 노드만 끈다. 노드에 파드가 붙으면 멈추고 `Ready` 로 돌아간다(`ScaleDownAborted` Event). 파드를 evict 하는 것은 운영자가 `onp.zzzinho.github.io/drain-now=true` 로 요청한 drain 뿐이다.
- **PDB 존중**: Eviction API 를 사용한다. PDB 와 컨트롤러 없는 파드를 다루는 방식은 `kubectl drain` 과 비슷하지만 같지는 않다. `kubectl drain` 은 `emptyDir` 볼륨이 있는 파드도 기본으로 거부하지만, ONP 는 막지 않는다. 관리되는 파드는 다른 노드에 다시 뜨고, 오토스케일러들도 흔히 그렇게 한다. 그 볼륨의 데이터는 사라진다.
- **컨트롤러가 없는 파드**: controller ownerReference 가 없는 파드는 evict 하면 다시 만들어지지 않는다. `do-not-disrupt` 파드와 똑같이 다룬다. force 가 아니면 evict 하지 않고, 남아 있는 동안 노드를 끄지 않는다.
- **`minNodes` 하한**: 풀이 minNodes 아래로 내려가는 스케일 다운은 거절. 하한은 Node 까지 Ready 인 `Ready` Machine 만 세고, 캐시를 거치지 않고 API 에서 읽는다(0.8.2) — Node 가 NotReady 인 멤버는 노드 손실 경로로 곧 `Off` 가 될 노드다.
- **`maxConcurrent`**: 풀당 동시에 내려가는 노드 수 제한 (기본 1). `Draining`, `ShuttingDown`, `drain-now` 를 기다리는 것을 함께 센다.
- **`onp.zzzinho.github.io/do-not-disrupt` 어노테이션**: Node 또는 Pod 단위 opt-out. 어노테이션이 붙은 Pod 가 있으면 — DaemonSet·static Pod 포함 — 그 노드는 스케일 다운 후보에서 제외. 수동 drain 은 그런 Pod 를 evict 하지 않고(force 제외), 남아 있는 동안 노드를 끄지 않아 drain timeout 뒤 `Ready` 로 돌아간다.
- **`drain.timeoutSeconds`**: 설정 가능. 기본 300s. 20 이상만 받는다 — drain 은 시작 뒤 한 폴링(10초) 동안 cordon 이 스케줄러에 반영되기를 기다린 다음에야 evict·빈 노드 판정을 하고 그 뒤 10초마다 확인하므로, 그보다 짧으면 빈 노드도 timeout 으로 끄지 못한다. CRD 검증이 생기기 전에 저장된 값은 검증이 막지 못하므로 컨트롤러도 20초를 하한으로 쓴다. 짧은 timeout 이 그대로 통하면 `consolidateAfter: 0` 인 풀에서 `Draining` 과 `Ready` 를 끝없이 오간다. 실제 evict 가 있으면 넉넉히 준다.
- **`drain.force`**: 기본 `false`. timeout 시 멈춤. `true` 는 NodePool 단위 명시적 opt-in 이고, 운영자가 요청한 drain 에만 효과가 있다.

기본값은 모두 **보수적인 쪽**. "조용히 데이터를 잃는 기본값은 없다"가 일관된 원칙.

### Failure Modes

| 실패 | 컨트롤러 동작 | 비고 |
| --- | --- | --- |
| 부트 타임아웃 (`bootTimeout` 내 Node Ready 없음) | Booting 중 reconcile 마다(부팅 시작 15초 뒤부터) `PowerOn` 재전송, 그래도 Ready 없으면 `Machine.status.state = Failed` + Event | `Failed` 뒤에도 boot timeout 동안은 늦게 올라올 수 있어 `maxNodes` 자리를 잡는다(0.8.4). 그 동안 막힌 파드의 `ScaleUpBlocked` 메시지에 그 Machine 이름과 자리가 풀리는 시각이 나온다(0.8.5). Node 가 늦게라도 Ready 면 `Ready`, 계속 꺼져 있으면 운영자의 `wake-now` 를 기다린다 |
| 매직 패킷 손실 (WoL ack 없음) | 같음 — Node Ready 신호로만 성공 판정 | provider 일반의 원칙 |
| Drain 행 (PDB 등) | uncordon(ONP 가 건 cordon 만) + `Ready` 로 복귀 + `DrainTimeout` Event(`onp_drain_failure_total{reason="drain_timeout"}`) | Event 와 condition 메시지에 남은 파드와 이유가 나온다. `force=true` 는 `do-not-disrupt` 파드와 컨트롤러 없는 파드까지 evict 하지만 PDB 는 그대로 존중한다. drain 중에 노드가 죽었으면 `Ready` 뒤에 노드 손실 경로로 `Off` 가 된다 |
| 자동 scale-down 을 시작한 뒤 파드가 붙음 | evict 하지 않는다. uncordon(ONP 가 건 cordon 만) + `Ready` 로 복귀 + `ScaleDownAborted` Event | 실패로 세지 않는다. 다시 `consolidateAfter` 동안 비어 있으면 끈다. uncordon 만 되고 `Ready` 쓰기가 실패한 뒤 파드가 떠나면, drain 을 시작한 지 10초(cordon 이 스케줄러에 반영되기를 기다리는 시간)가 지났을 때는 그 drain 을 이어 가지 않는다. 10초 안이면 다시 cordon 하고 이어 간다 |
| 컨트롤러 재시작 | reconcile 재개 — `Machine.status` 가 source of truth | CRD-driven 상태 머신의 이점 |
| onp-wol-agent 도달 불가 (power-on 요청 자체가 에러) | `Off` 유지, `PowerOnFailed` Event + `PowerOnSucceeded=False`, 15초마다 재시도(같은 에러의 Event 는 5분마다, 0.8.6). 이번 깨우기의 첫 실패부터 `--power-on-retry-timeout`(기본 30분)이 지나도 실패하면 `Failed`(reason `PowerOnTimeout`) + Event, wake-now 제거 (0.8.3) | 재시도 동안은 `maxNodes` 자리를 잡고, `ScaleUpBlocked` 메시지에 그 Machine 이름이 나온다. `Failed` 뒤에도 boot timeout 동안은 늦게 켜질 수 있어 자리를 잡고, 메시지에 이름과 자리가 풀리는 시각이 나온다(0.8.5). 그 뒤는 부트 타임아웃과 같다 |
| onp-shutdown-agent 도달 불가 / 노드가 안 꺼짐 | shutdown timeout(`--shutdown-timeout`, 기본 5분) 초과 시 `Failed` + Event(`onp_drain_failure_total{reason="shutdown_timeout"}`). Node 가 그 뒤에 NotReady 가 되면 grace 후 `Off`(NodeLost), 그 밖에는 운영자의 `wake-now` 로만 벗어난다 | 켜져 있는 동안 `maxNodes` 자리로 센다. Phase 2: provider.PowerOff hard-cut fallback |
| Ready 노드가 외부 요인으로 NotReady | grace(`--node-loss-grace-period`, 기본 1분) 후 `Off` + Event. scale-down 은 이 노드를 drain 대상으로 고르지 않고(빈 노드 타이머 해제), 수동 `drain-now` 가 있어도 drain 보다 이 경로가 먼저다. grace 안에 Node 가 돌아오면 남은 `drain-now` 로 drain 이 시작되고, `Off` 까지 가면 `drain-now` 는 지워진다(0.8.2) | scale-up 이 pending 파드로 자연 복구. flap 방지용 grace. 이미 꺼진 노드를 drain 하면 power-off 를 확인할 수 없어 shutdown timeout 후 `Failed` 로 굳는다 |
| power-off 요청 전부터 NotReady (네트워크 단절 등) | `Off` 로 확정하지 않음 — NotReady 전이가 `shutdownStartTime` 이후여야 꺼진 증거. shutdown timeout 후 `Failed`, 그 뒤에도 Node 가 내려간 시각이 실패보다 앞서면 `Off` 로 옮기지 않는다 | 켜진 채 단절된 노드를 "꺼짐" 으로 기록하지 않기 위함 |
| ShuttingDown 중 노드가 다시 부팅 | shutdown-agent 가 다시 끄지 않음(`PowerOffSkipped` Event) → shutdown timeout 후 `Failed` | 호스트 부팅 시각(`/proc/stat` btime)이 요청보다 뒤인지로 판정 |
| 같은 Node 를 가리키는 Machine 둘 이상 | 모든 전원 동작 정지 + `DuplicateNode` Event, 1분마다 재확인(Event 는 5분마다, 0.8.6) | `spec.nodeName` 은 불변이라 생성 시점의 중복만 가능 |
| 풀 template 을 API 가 거절 (잘못된 라벨 값 등) | `TemplateRejected` 로 `Failed` + Event (wake-now 제거). 1분마다 다시 적용하고, 받아들여지면 `Ready`. 그 동안 status 는 쓰지 않는다 | taint 는 key+effect 로 병합하므로 값 변경은 거절되지 않음 |
| 노드는 켜져 있는데 Machine 은 `Off` | 전원 명령 없이 `Ready` 로 편입 + `Adopted` Event | NodeLost 뒤 복구, 수동 power-on, 이미 켜진 노드 위에 Machine 생성 |
| `spec.capacity` 가 Node allocatable 과 다름 | `CapacityDrift` Warning Event 만. 기본 자원은 Ready 때, 선언된 확장 자원은 `Ready → Draining` 때 비교. memory 는 1Mi 까지 같다고 본다(0.8.6) | 자동 수정 없음. fit 은 기본 자원에 spec 과 마지막 보고값 중 작은 값을 쓰지만 확장 자원은 선언을 믿으므로, 확장 자원 경고는 그 Machine 이 쓸 수 없는 장치 때문에 깨워질 수 있다는 뜻. drain 이 device plugin 등록 전에 시작되면(Ready 직후 수동 drain-now) 거짓 경고가 날 수 있고, drain 되지 않는 노드는 확장 자원을 비교하지 않는다 |
| 깨운 노드가 Ready 인데 파드가 아직 못 뜸 | Ready 후 2분(readySettle) 동안은 같은 파드를 위해 다른 Machine 을 깨우지 않고, scale-down 도 그 노드를 빈 노드로 판정하지 않음(0.8.2) | GPU device plugin 등록 지연 등. 두 컨트롤러가 같은 상수·같은 기준(Ready condition 의 `lastTransitionTime`)을 쓴다. 고정 창이라 그보다 오래 막히면 헛된 깨우기로 판정하고 다음 Machine 을 깨운다(3.3) |
| drain 중 노드에 always-on 라벨 | drain 중단, ONP cordon 해제, `Ready` 로 복귀 + `DrainRefused` Event | shutdown-agent 도 always-on 노드에는 배치되지 않음 |

원칙은 일관된다: **모호한 성공은 만들지 않는다**. 의심스러우면 `Failed` 로 옮기고, Node 나 사람이 답을 줄 때까지 추측하지 않는다.

### Network

WoL 은 보통 같은 L2 세그먼트의 브로드캐스트로 전달된다. 이 물리적 제약이 wol-agent 의 배치를 정한다 — agent 는 **타깃 머신과 같은 서브넷에 있어야** 한다.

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

Phase 1 은 **단일 서브넷**을 가정한다 — wol-agent DaemonSet 인스턴스가 하나의 서브넷만 커버. 다중 서브넷이 필요해지면 (a) 서브넷별 wol-agent DaemonSet 을 별도 배치하고, (b) `Machine.spec.power.wol.subnet` (또는 동등한 라벨) 로 어느 agent 가 깨워야 할지 라우팅한다. 이 구조는 Phase 1 의 인터페이스를 깨지 않는다 — Phase 3 에서 mini doc 으로 다룬다.

### Leader Election

두 replica 가 동시에 reconcile 하면 같은 Machine 에 대해 모순된 전원 명령이 발행될 수 있어, active 는 항상 하나로 둔다. 기본은 replica 하나이고, 표준 `coordination.k8s.io/Lease` 로 하나만 active 가 된다. replica 가 하나여도 Lease 가 필요하다. 노드가 API 서버와 끊기면 Kubernetes 가 다른 노드에 새 파드를 띄우지만, 끊긴 노드의 옛 프로세스는 계속 돌 수 있다. failover 시간을 줄이려면 replica 를 2~3 으로 둔다. `controller.leaderElect: false` 면 `Recreate` 전략을 쓴다. leader election 없이 replica 를 늘리면 차트가 렌더링을 거부한다.
