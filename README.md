# ONP — On-Prem Node Provisioner

[English](README.en.md)

[![CI](https://github.com/zzzinho/on-prem-node-provisioner/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/zzzinho/on-prem-node-provisioner/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.27-00ADD8.svg)](go.mod)
[![API](https://img.shields.io/badge/API-onp.zzzinho.github.io%2Fv1alpha1-orange.svg)](api/v1alpha1)

꺼져 있는 물리 노드를 필요할 때 Wake-on-LAN 으로 켜고, 비면 끄는 Kubernetes 컨트롤러.

- **켜기**: 스케줄되지 못한 파드가 올라갈 수 있는 노드를 골라 켬.
- **끄기**: 파드가 없는 노드만 자동으로 끔. 끄는 중에 파드가 붙으면 멈춤.
- **설정**: 정책은 `NodePool`, 물리 노드 하나는 `Machine` 으로 선언.

이미 클러스터에 join 된 노드의 전원만 다룸. OS 설치, 클러스터 join, 파드 스케줄링은 하지 않음.

## 동작 방식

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

## 요구 사항

- Kubernetes 1.25 이상, Helm 3.8 이상
- 항상 켜진 노드 하나 이상(보통 컨트롤 플레인). 깨울 노드와 같은 L2 네트워크에 있고, TCP 9119 포트가 비어 있어야 함.
- 깨울 노드: 클러스터에 join 돼 있고, systemd 를 쓰고, BIOS 와 NIC 에서 WoL 이 켜져 있어야 함.
- shutdown-agent 를 위한 privileged 파드 허용

## 빠른 시작

> [!WARNING]
> `Machine` 을 만들면 이미 켜져 있던 노드도 ONP 가 끌 수 있음. WoL 이 동작하지 않으면 꺼진 노드는 사람이 켜야 하므로, 먼저 [WoL 확인](docs/operations.md#wol-확인) 필요.

**1. 노드에 라벨 달기**

```bash
# 꺼지면 안 되는 노드. 컨트롤 플레인 노드에는 모두 지정 필요
kubectl label node <always-on-node> onp.zzzinho.github.io/always-on=true
# ONP 가 켜고 끌 노드
kubectl label node worker-1 onp.zzzinho.github.io/managed=true
```

**2. 설치**

```bash
kubectl create namespace onp-system
kubectl label ns onp-system pod-security.kubernetes.io/enforce=privileged
helm install onp oci://ghcr.io/zzzinho/charts/onp --version 0.11.0 -n onp-system
kubectl -n onp-system get pods -o wide   # 모두 Running 이고, worker-1 에 shutdown-agent 가 있어야 함
```

**3. NodePool 과 Machine 만들기**

아래 내용을 `onp.yaml` 로 저장하고 `kubectl apply -f onp.yaml` 실행.

```yaml
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: NodePool
metadata:
  name: edge
spec:
  maxNodes: 5                    # 동시에 켤 수 있는 노드 수
  machineSelector:
    matchLabels: { onp.zzzinho.github.io/pool: edge }
  template:
    labels: { onp.zzzinho.github.io/pool: edge }  # 깨운 Node 에 붙일 라벨
  disruption:
    consolidationPolicy: WhenEmpty
    # consolidateAfter: 5m       # 노드가 이만큼 비어 있으면 끔. 5단계에서 켜기
---
apiVersion: onp.zzzinho.github.io/v1alpha1
kind: Machine
metadata:
  name: worker-1
  labels: { onp.zzzinho.github.io/pool: edge }  # 풀의 machineSelector 와 같아야 함
spec:
  nodeName: worker-1
  capacity: { cpu: "8", memory: 31Gi }  # kubectl get node worker-1 -o jsonpath='{.status.allocatable}' 의 값
  power:
    provider: wol
    wol:
      macAddress: "aa:bb:cc:dd:ee:ff"
```

**4. 끄고 켜 보기**

아래 명령은 worker-1 의 파드를 내보내고 전원을 끔. 파드의 `emptyDir` 데이터는 사라짐.

```bash
kubectl annotate machine worker-1 onp.zzzinho.github.io/drain-now=true
kubectl get machines -w          # Ready → Draining → ShuttingDown → Off
```

이 노드가 필요한 파드를 만들면 다시 켜짐.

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

**5. 자동으로 끄기**

노드가 다시 켜진 것을 확인했으면 `consolidateAfter` 의 주석을 풀고 다시 적용. `demo` 를 지우면 잠시 뒤 노드가 꺼짐.

```bash
kubectl apply -f onp.yaml
kubectl delete deployment demo
```

## 자주 쓰는 명령

| 하려는 일 | 명령 |
|---|---|
| 지금 켜기 | `kubectl annotate machine <이름> onp.zzzinho.github.io/wake-now=true` |
| 지금 끄기 | `kubectl annotate machine <이름> onp.zzzinho.github.io/drain-now=true` |
| 자동으로 끄지 않게 하기 | `kubectl annotate node <이름> onp.zzzinho.github.io/do-not-disrupt=true` |
| 켜지거나 꺼지지 않는 이유 보기 | `kubectl describe machine <이름>`, `kubectl describe pod <이름>` |

설정, 업그레이드, 제거, 메트릭, 트러블슈팅은 [운영 안내](docs/operations.md) 참고.

## 프로젝트 상태

아직 0.x 버전이라 버전 사이에 호환되지 않는 변경이 있을 수 있음.

- **실제 하드웨어에서 확인함**: 0.10.0. WoL 노드 한 대가 있는 microk8s 클러스터.
- **아직 확인하지 않음**: 여러 노드를 함께 켜고 끄는 풀, arm64 노드, 다른 배포판.
- 전원 켜기는 Wake-on-LAN 만 지원. IPMI·Redfish 는 계획에 있음.

## 문서

- [0.9.0 이하에서 옮기기](docs/upgrade-from-0.9.md)
- [설계 문서](docs/DESIGN.md), [로드맵](ROADMAP.md)
- [기여 방법](CONTRIBUTING.md), [보안 취약점 신고](SECURITY.md)

## 라이선스

[Apache License 2.0](LICENSE)
