# ONP — Roadmap

**ONP (On-Prem Node Provisioner)** — pending 파드의 spec 을 보고 적합한 on-prem 물리 노드를 Wake-on-LAN 으로 깨우고, 비면 안전하게 drain 후 전원을 끄는 Kubernetes 컨트롤러. 전원 제어는 pluggable (Phase 1 = WoL, 이후 IPMI/Redfish 확장 예정).

> 자세한 설계는 [`docs/DESIGN.md`](docs/DESIGN.md), 코드 작성 가이드는 [`CLAUDE.md`](CLAUDE.md) 참조.

---

## 작업 스타일

**에자일 / 수직 슬라이스 (walking skeleton)**.

- Phase 1 은 5 개의 milestone (M1~M5) 로 쪼갠다. 각 milestone 은 **end-to-end 로 동작하는 가장 작은 단위**.
- 매 milestone 끝에 **데모 가능한 상태**가 남는다 — "이만큼은 실제로 작동한다".
- horizontal layer 를 모두 쌓아두고 마지막에 연결하는 방식 (CRD → controller → wake → ...) 은 피한다. 대신 첫 milestone 부터 진짜 노드를 깨운다.
- milestone 안의 task 순서/세부는 가변. 진행하며 발견되는 것에 맞춰 조정.

---

## Design Defaults (Phase 1 합의)

- 노드는 이미 join 된 상태로 단순 재기동 (OS/kubelet 은 운영자 책임)
- Node 객체는 NotReady 로 유지 (삭제하지 않음) — 0.8.0 부터 NodePool `nodeRetention: Delete` 로 opt-in 삭제 가능, 기본값은 여전히 유지(`Retain`)
- 컨트롤러/agent 는 컨트롤 플레인 노드(항상 켜짐)에 호스팅 — toleration 명시
- `/metrics` 노출만 제공, Prometheus 설치는 사용자 몫
- `Machine.name` = `Node.name` (Phase 1 단순화)
- Drain 기본값: `force: false` — timeout 시 멈춤 + Failed 전이
- Leader election: `coordination.k8s.io/Lease`

---

## Phase 0 — 설계 ✅

- [x] 프로젝트 이름 확정 (`wolscaler` → `ONP`)
- [x] 디렉터리 rename (`wolscaler` → `onp`)
- [x] `docs/DESIGN.md` — Google 스타일 디자인 doc (5 섹션, mermaid 5개)
- [x] `CLAUDE.md` — 코드 작성 시 자동 로드되는 한 페이지 가이드
- [x] TODO 를 수직 슬라이스 구조로 재구성

---

## Phase 1 — MVP (M1 → M5)

**상태: 완료 ✅** — M1~M5 + 정합성 패스(C1~C7) 전부 구현·머지(PR #5, 차트 0.6.0), 155 단위 테스트 + 실하드웨어 E2E #1~#4 통과. 수직 슬라이스(WoL wake → 자동 scale-up → 안전 scale-down → 운영 폴리시)가 실하드웨어에서 검증됨. 노드 WoL 하드웨어 한계는 아래 "메모 / 결정 기록" 참조(ONP Non-Goal).

각 milestone 의 **Definition of Done** 은 "이걸 사람한테 보여줄 수 있다" 수준의 데모 가능 상태.

---

### M1 — Walking Skeleton: WoL 자체가 동작함을 증명

**Definition of Done**: 작은 CLI 바이너리로 `<MAC>` 을 받아 매직 패킷을 보내, **실제 물리 노드가 부팅된다**. Kubernetes 도, CRD 도, controller 도 없음.

**왜 이걸 먼저?** — 전체 시스템의 가장 기반 가정 "WoL 이 이 네트워크에서 진짜로 동작한다"를 가장 싸게 검증. 나중에 controller / agent 로 감싸도 이 한 줄이 작동 안 하면 전부 무의미.

- [x] `git init` (사용자가 직접)
- [x] `.gitignore`
- [x] `go mod init` → 모듈 경로 `github.com/zzzinho/on-prem-node-provisioner` (레포명과 일치, 코드 브랜드는 `onp` 유지)
- [x] `LICENSE` (Apache 2.0), 최소 `README` 뼈대
- [x] `internal/power/wol/magic.go` — `BuildPacket` + `Send` (SO_BROADCAST 설정 포함, 표준 라이브러리만)
- [x] `internal/power/wol/magic_test.go` — 테이블 기반 6 케이스, `go test -race` 통과
- [x] `cmd/wol-probe/main.go` — CLI: `wol-probe <mac> [broadcast]`
- [x] `go build / vet / test / gofmt` 모두 통과
- [x] **검증 완료** (2026-05-30): 같은 L2 세그먼트의 항상-켜진 노드에 `hostNetwork` 파드로 `wol-probe` 를 띄워, 꺼져 있던 타깃 노드를 매직 패킷으로 실제로 깨움.
  - 타임라인(상대): 송신 → ping 응답 +41s → 노드 `Ready=True` +75s.
  - 배포 메모: 클러스터에 레지스트리가 없어 이미지 pull 대신 `kubectl cp` 로 바이너리 주입 (Docker 이미지 빌드/스모크는 별도로 검증 완료). `onp-wol-agent`(M2)가 같은 코드를 hostNetwork DaemonSet 로 감싸면 동일 경로가 재현됨 — 라우팅 경계 너머로는 L2 broadcast 가 안 넘는 게 정확히 이 분리 이유.

---

### M2 — 최소 컨트롤러: 선언적으로 노드를 깨움 — `DESIGN.md` 3.1, 3.2, 3.4

**Definition of Done**: `kubectl apply -f machine.yaml` 한 뒤 `kubectl annotate machine/<node> onp.io/wake-now=true` 하면 노드가 깨어나고, `Machine.status.state` 가 `Off → Booting → Ready` 로 자동 전이된다. pending pod 감지는 아직 없음 — 트리거는 어노테이션.

**왜 이걸?** — controller / agent / CRD / power provider / 상태 머신을 한 번에 통합. 자동화는 다음 milestone 의 일. **M1 의 `internal/power/wol` 코드를 agent 가 그대로 재사용**한다.

**기반 결정** (M2 착수 시 확정):

- 스캐폴딩: **controller-gen + controller-runtime 직접 레이아웃** (kubebuilder full init 아님 — 멀티 바이너리·기존 파일 보존, 의존성 가볍게).
- 컨트롤러 → wol-agent 전송: **HTTP/JSON (표준 라이브러리)**. `PowerProvider` 구현 내부에 숨겨 추후 교체 가능 (`DESIGN.md` 3.3 갱신됨).
- 이미지 배포: **자체 zot OCI 레지스트리 (`<registry>/onp/...`)** (microk8s containerd 익명 pull, pullSecret 불필요).
- 배포 방식: **Helm 차트 (`charts/onp/`)** — M2 부터 도입하고 마일스톤마다 컴포넌트를 더한다 (M4 shutdown-agent, M5 PSA·packaging). 생 manifest 는 두지 않는다.
- 검증 대상: **실제 microk8s 클러스터의 물리 노드** (kind 아님).
- `bootTimeout`: 컨트롤러 플래그 `--boot-timeout=10m` 상수. NodePool 이동은 M3.
- Leader election: M2 는 1 replica, Lease 는 M5.

각 서브슬라이스 끝에 **관찰 가능한 체크포인트**가 남는다.

#### M2.0 — 스캐폴드

- [x] `api/v1alpha1/` — `groupversion_info.go` (`onp.io/v1alpha1`) + `machine_types.go` (`nodeName`, `capacity`, `power.provider`, `power.wol.{macAddress, broadcastAddress}`, `status.state`, `status.conditions`)
- [x] controller-gen 도입 — deepcopy + CRD yaml 생성 (`make generate` / `make manifests` 류 타깃)
- [x] `cmd/onp-controller/main.go` — 빈 manager (scheme 등록, CRD 설치 확인만)
- [x] ✅ 체크포인트: `kubectl apply machine.yaml` → `kubectl get machine` 동작

#### M2.1 — provider + agent (M1 재사용)

- [x] `internal/power/provider.go` — `PowerProvider` 인터페이스 + `Capabilities` + registry + `ErrUnsupported`
- [x] `internal/power/wol/{wire.go, client.go}` — **순수(k8s-free)** wire 타입 + agent HTTP 클라이언트
- [x] `internal/power/wolprovider.go` — `*Machine` 결합 wol provider, capabilities `{CanPowerOn: true}` (agent 경량화 위해 순수 `wol` 패키지와 분리 — ROADMAP 원안의 `wol/provider.go` 에서 변경)
- [x] `internal/agent/server.go` + `cmd/onp-wol-agent/main.go` — hostNetwork HTTP `POST /wake` → `wol.Send`(M1), slog 로깅, **k8s 의존성 0**
- [x] ✅ 체크포인트: 같은 L2 의 항상-켜진 노드에서 agent 가 실제 LAN broadcast 송신 (204 + JSON 로그) 검증 완료

#### M2.2 — reconciler wake 경로

- [x] `internal/controller/machine_controller.go`:
  - 어노테이션 `onp.io/wake-now=true` + `state=Off` → `provider.PowerOn` → `state=Booting`
  - Node watch (`EnqueueRequestsFromMapFunc` + `spec.nodeName` field indexer) → 대상 Node Ready → `state=Ready` + 어노테이션 제거
  - `bootTimeout` 경과(Ready 미관찰) → `state=Failed` + Event; PowerOn 실패는 `Off` 유지 + backoff 재시도
  - 컨트롤러 재시작에도 idempotent (source of truth = `status.state`)
- [x] `internal/controller/machine_controller_test.go` — **fake client + fake clock/provider**, 5개 전이 케이스 (envtest 대신 hermetic)
- [x] RBAC(`config/rbac/role.yaml`) 생성, `status.bootStartTime` CRD 필드 추가
- [x] ✅ 체크포인트: 실제 클러스터에서 타깃 노드 Machine 어노테이션 → `Off → Booting → Ready` 라이브 검증 (Events 로 확인)

#### M2.3 — Helm 차트 + 배포 + E2E

- [x] `charts/onp/` Helm 차트:
  - `crds/onp.io_machines.yaml` — 생성 CRD 복사 (Helm `crds/` 규약, byte-identical)
  - `templates/` — controller Deployment, wol-agent DaemonSet(`hostNetwork: true`, `onp.io/always-on` nodeSelector) + Service(ClusterIP 9119), ClusterRole/Binding + SA, hardened securityContext(nonroot·drop ALL·readonly fs)
  - `values.yaml` — 이미지 registry/repo/tag, placement(nodeSelector/toleration), `bootTimeout`
- [x] 파라미터화 `Dockerfile` (`--build-arg BIN`, `distroless/static:nonroot`, `$BUILDPLATFORM` 크로스컴파일) — controller/agent/wol-probe 공용
- [x] 이미지 빌드/푸시 → `<registry>/onp/{onp-controller,onp-wol-agent}:0.1.0` (자체 레지스트리, 익명 pull)
- [x] `securityContext.runAsUser: 65532` — distroless `USER nonroot`(비숫자) + `runAsNonRoot` 검증 이슈 해결
- [x] ✅ **검증 (E2E)**: `helm install onp ./charts/onp -n onp-system` → microk8s 배포(controller Deployment + wol-agent DaemonSet) → Machine 어노테이션 → **배포된 controller→Service→agent 가 실제 패킷 송신**, `Off→Booting→Ready`(Events). 물리 wake(타깃 노드 OFF→부팅)는 별도로 실증.

---

### M3 — Pending Pod 자동 wake: 첫 자동 스케일 업 — `DESIGN.md` 3.3 (Scale-up)

**Definition of Done**: 풀의 모든 노드를 꺼둔 상태에서 Pod 을 apply 하면, 적합한 Machine 이 **자동으로** 깨어나고 Pod 가 스케줄된다. 어노테이션 불필요.

- [x] `api/v1alpha1/nodepool_types.go` — NodePool CRD 전체 스키마 (`minNodes`/`maxNodes`/`machineSelector`/`template`/`disruption`/`cooldown`/`drain` — M3 미사용 필드는 전방호환 자리, cluster-scoped `np`)
- [x] NodePool reconciler — `machineSelector` 멤버십 → `status.totalMachines`/`readyMachines` 집계 (fake client 테스트 + 라이브 검증 `total=2 ready=1`)
- [x] Pod watcher — `PodScheduled=False, Reason=Unschedulable` 만 큐잉 (predicate 필터)
- [x] Fit checker (`internal/scheduler/fit.go`) — 리소스 + nodeSelector + tolerations + required nodeAffinity. kube-scheduler framework 의존 X (predicate 는 `k8s.io/component-helpers` 위임, 17개 단위 테스트)
- [x] 후보 Machine 선정 로직: off 상태 + pool 멤버 + fit pass → best-fit (가장 작은 capacity 우선) + in-flight 가드(중복 wake 방지), 어노테이션 트리거로 M2.2 wake 경로 재사용
- [x] `maxNodes`, `cooldown.scaleUp` 적용 (per-pool 가드, cooldown 은 `NodePool.status.lastScaleUpTime` 앵커 + 정확한 requeue, fake-clock 테스트)
- [x] **검증 (E2E #1)**: 풀의 모든 노드 끄기 → `kubectl run pod ...` → 자동 wake + 스케줄 확인
  - 실하드웨어에서 전 구간 통과(0.2.0 배포): unschedulable 파드 → scaleup 이 best-fit Machine 선정 → `wake-now` → PowerOn(WoL 매직 패킷) → 노드 부팅 → Node Ready → Machine Ready → kube-scheduler 가 파드를 해당 노드에 바인딩. **wake 송신부터 Ready+스케줄까지 ~40초.**
  - 검증 노트: 타깃 노드가 ICMP 를 차단하므로 liveness 는 ICMP ping 이 아니라 **Node Ready / arping(L2)** 로 판정해야 함. 노드의 WoL 무장(`ethtool wol g`)은 비영속이라 재부팅 시 풀릴 수 있음 — 검증 전 무장 상태 확인 필요(ONP 외부 / 노드 운영자 책임).

---

### M4 — Safe Shutdown: 첫 자동 스케일 다운 — `DESIGN.md` 3.3 (Scale-down), 5.DisruptionSafety

**Definition of Done**: 모든 Pod 을 지우면 `consolidateAfter` 후 빈 노드가 **자동으로** drain (PDB 존중) 되고 전원이 꺼진다. 상태 전이 `Ready → Draining → ShuttingDown → Off` 확인.

- [x] `cmd/onp-shutdown-agent/` DaemonSet (`privileged: true`, hostPID) — M4.0
  - [x] 자기 호스트의 Machine 만 watch (predicate 필터, RBAC read-only `machines` get/list/watch)
  - [x] `state == ShuttingDown` 감지 시 `nsenter -t 1 systemctl poweroff` (graceful; 멱등 sync.Once)
- [x] `disruption.consolidationPolicy: WhenEmpty` + `consolidateAfter` 처리 — M4.2 (`ScaleDownReconciler`: 빈 노드가 `consolidateAfter` 동안 유지되면 `onp.io/drain-now` 트리거 → M4.1 drain 경로 재사용. policy/consolidateAfter 둘 다 명시 opt-in 이어야 동작 — 둘 중 하나라도 없으면 자동 scale-down off)
- [x] Empty 노드 감지 (DaemonSet / static pod 제외) — M4.2 (`status.emptySince` 앵커, drain 완료 판정과 동일한 evictable 정의 공유 — DaemonSet/mirror/terminating/finished 제외, fake-clock 단위 테스트)
- [x] cordon → Eviction API (PDB 존중) → `state=ShuttingDown` — M4.1 (`onp.io/drain-now` 트리거, DaemonSet/mirror/terminating 제외, Eviction 주입형으로 단위 테스트)
- [x] `drain.timeoutSeconds` (기본 300s, NodePool 해석) 초과 시 `state=Failed` + uncordon + Event (`force=false` 기본) — M4.1
- [x] PSA `privileged` 네임스페이스 격리 매니페스트 — M5.4 에서 옵션 `namespace.yaml`(`createNamespace` 게이트) + NOTES/README 의 `kubectl label ns ... enforce=privileged` 안내로 완료
- [x] Node NotReady 감지 시 `state=Off` 전이 — M4.0 (MachineReconciler `ShuttingDown→Off`, 실하드웨어 검증: agent `PoweringOff` → controller `PoweredOff`)
- [x] **검증 (E2E #2)** — 실하드웨어 통과 (2026-06-03, 차트 0.4.0 배포). 두 경로 모두 검증:
  - **성공경로**: 빈 노드(desktop1) → `consolidateAfter` 60s 경과 → `ScaleDown` 이벤트("empty for 1m0s") → 자동 `drain-now` → `Draining`(빈 노드라 즉시) → `DrainSucceeded` → shutdown-agent `PoweringOff` → Node NotReady → `state=Off`. 재기상(실 WoL 부팅 ~54s)으로 복구.
  - **안전경로**: PDB(`pg-primary`, ALLOWED DISRUPTIONS=0)로 보호된 CNPG `pg-1` 이 있는 노드에 drain → eviction 차단 → `drain.timeoutSeconds`(30s) 초과 → `DrainTimeout` Warning + **uncordon + `state=Failed`**. **pg-1 은 한 번도 안 내려감** — "조용히 데이터를 잃지 않는다" 기본값 실증.
  - 검증 노트: desktop1 의 GPU 핀 워크로드(Knative LLM)는 KPA 가 재배치하므로 빈 노드를 만들려면 수동 cordon 필요. **발견한 갭**: scale-down 이 cordon 한 노드를 재기상해도 ONP 가 자동 uncordon 하지 않음 → scale-up 으로 깨운 노드가 unschedulable 로 남을 수 있음. wake→Ready 경로에서 uncordon 필요 (아래 M5 항목 참조).

---

### M5 — 운영 폴리시 + 배포 가능성 — `DESIGN.md` 5 (DisruptionSafety, Observability)

**Definition of Done**: `helm install onp ./charts/onp` 한 번으로 클린 클러스터에서 전체 동작. 운영 안전장치(minNodes, cooldown, do-not-disrupt, maxConcurrent) 모두 작동. `/metrics` 로 핵심 메트릭 노출. README 만으로 다른 사람이 설치 가능.

**기반 결정 / 리뷰 반영** (M5 착수 시 확정):

- M4 직후 전체 코드 리뷰 → destructive path 는 안전(Eviction/PDB/force-off/노드 신원 이중방어)하나 운영 안전장치 미구현 확인. minNodes 하한이 1순위 갭.
- 스키마 4필드 추가 (모두 additive): `disruption.maxConcurrent`(기본 1), `status.lastScaleDownTime`, Machine `status.shutdownStartTime`/`notReadySince`.
- 리뷰에서 나온 상태머신 갭 2개 포함: **A1** shutdown 타임아웃→`Failed`, **A2** 외부 노드 손실 시 grace 후 `Ready→Off`.
- emptiness ↔ evictability 분리 (`isWorkload` vs `isDrainable`) — do-not-disrupt 를 단일 술어에 넣는 함정 회피.
- Leader election 은 wiring + lease RBAC 만, 차트 기본은 1 replica / off (전원 컨트롤러는 단일 결정자가 안전).

- [x] `minNodes` 하한 보장 — 풀이 minNodes 아래로 내려가는 스케일 다운 거절 (`ScaleDownReconciler.triggerScaleDown`, keptOn 카운트는 in-flight drain 제외)
- [x] `maxConcurrent` — 풀당 동시 Draining 노드 수 제한 (기본 1, `disruption.maxConcurrent` nil→1)
- [x] `onp.io/do-not-disrupt` 어노테이션 (Node/Pod 단위) 존중 — Node=scale-down 제외, Pod=노드 non-empty 취급 + 수동 drain hard-guard (force 아니면 evict 안 함→timeout→Failed)
- [x] `cooldown.scaleDown` 적용 (`status.lastScaleDownTime` 앵커, `stampScaleDown`/`coolingDownUntil` = scaleUp 대칭)
- [x] **wake→Ready 시 자동 uncordon** (E2E #2 에서 발견) — `Booting→Ready` 에서 `onp.io/cordoned-by-onp` 마커가 붙은 ONP 자신의 cordon 만 해제 (운영자 수동 cordon 과 구분). M4 단계에서 선반영됨.
- [x] **A1 — shutdown 타임아웃** (리뷰): `ShuttingDown` 에서 Node 가 `--shutdown-timeout`(기본 5m) 내 NotReady 안 되면 `Failed` (무한 폴링 제거).
- [x] **A2 — 외부 노드 손실** (리뷰): `Ready` Machine 의 Node 가 ONP drain 없이 NotReady → `--node-loss-grace-period`(기본 1m) 후 `Off` (scale-up 이 자연 복구; blip 흡수).
- [x] Leader election (`coordination.k8s.io/Lease`) — wiring + `LeaderElectionReleaseOnCancel` + 조건부 lease RBAC. 차트 기본 1 replica/off.
- [x] `/metrics` 노출 (`onp_` 5종, controller-runtime 레지스트리):
  - [x] `onp_nodes_total{pool, state}` (gauge) — scrape-time Collector
  - [x] `onp_scale_up_latency_seconds` (histogram) — BootStartTime→Ready
  - [x] `onp_power_on_total{provider, result}` (counter)
  - [x] `onp_drain_failure_total{reason}` (counter) — drain_timeout / shutdown_timeout
  - [x] `onp_pending_unschedulable` (gauge) — scrape-time Collector
- [x] Kubernetes Events 발행 (Machine / NodePool / 관련 Pod) — NodePool `Membership` 이벤트 추가, Machine/Pod 는 기존
- [x] Status Conditions 표준화 (`PowerOnSucceeded`, `DrainSucceeded`, `Ready`) — `setCondition` 표준 패턴
- [x] `charts/onp/` Helm 차트 마무리 — PSA(옵션 namespace 템플릿)·lease RBAC·values 정리·신규 플래그·버전 0.5.0
- [x] README: 설치 가이드, 샘플 `NodePool` / `Machine` YAML, 운영 폴리시 표, 메트릭, 트러블슈팅
- [x] **검증 (E2E #3)** — 실하드웨어 전수 통과 (2026-06-06, 차트 0.5.0 배포, microk8s desktop/desktop1). 12개 Phase + auto-uncordon: 설치/CRD, leader election, 메트릭 5종, 실 WoL wake(×4)·scale-up latency, minNodes 하한, 실 poweroff(×3), do-not-disrupt Pod/Node, drain.force, A1 shutdown 타임아웃, A2 노드 손실, cooldown.scaleDown 모두 관측. 목적 기능(wake / scale-down / do-not-disrupt / force) 재현 절차는 `docs/e2e/`.
  - `maxConcurrent` 직렬화는 단일 wakeable 노드라 미관측(단위 테스트 `TestScaleDownDefersAtMaxConcurrent` 커버).
  - **발견**: (1) Helm 은 `helm upgrade` 시 `crds/` 를 갱신하지 않음 → 업그레이드 후 `kubectl apply -f charts/onp/crds/` 필요. (2) 관리 노드는 NodePool `template.labels` 를 실제로 carry 해야 wake 후 스케줄됨 → C3 에서 ONP 가 Ready 시 자동 적용으로 해소. 둘 다 README 트러블슈팅 반영.

---

### M5.6 — Phase 1 정합성 패스 (DESIGN ↔ 코드 ↔ CLAUDE 불변식)

**왜**: M5 완료 후 디자인 doc·CLAUDE.md 의 안전/확장 불변식 대비 전수 점검에서 7개 갭(C1~C7)을 확정. 모두 additive 또는 동작 강화이고 인터페이스/CRD 스키마는 안 깨짐. 단위 테스트 동반(155 통과). 실하드웨어 재검증 완료 — 아래 E2E #4.

- [x] **C1** — operator cordon 흡수 방지: ONP 가 자기 cordon 에 `onp.io/cordoned-by-onp` 마커를 달고, wake/timeout uncordon 시 **마커가 있는 노드만** 해제 (운영자 수동 cordon 보존).
- [x] **C2** — stale `onp.io/drain-now` 정리: `Off`/`Booting`/`Draining` 진입 시 잔존 drain-now 어노테이션 제거 (재기상 후 즉시 재drain 방지).
- [x] **C3** — Ready 시 `NodePool.template.labels`(Machine `spec.labels` 우선) + `template.taints` 를 Node 에 적용 + `spec.capacity` vs `Node.status.capacity` drift 경고 Event(`CapacityDrift`).
- [x] **C4** — 한 Machine 이 복수 NodePool 에 매칭되는 충돌 감지: scale-down 보류 + `PoolConflict` Warning Event (DESIGN 3.2 의 "충돌을 감지해 Event 로 알리고 reconcile 보류" 실현).
- [x] **C5** — wol-agent 인증: 컨트롤러↔agent 공유 bearer token(constant-time 비교, `MaxBytesReader`), Helm 토큰 Secret 자동 생성·persist, controller split-brain 가드. (hostNetwork 라 NetworkPolicy 불가 → 토큰이 실질 방어.)
- [x] **C6** — shutdown-agent 가 `spec.shutdown.provider` 존중: non-agent provider 선택 시 agent 가 전원 안 끔 (Phase 2 hard-cut 경로와 충돌 방지).
- [x] **C7** — `PowerProvider.PowerStatus` 반환을 `(power.State, error)` 로 안정화 (DESIGN 3.4 인터페이스와 일치, IPMI/Redfish 확장 대비).
- [x] **검증 (E2E #4)** — 실하드웨어 통과 (2026-06-15, 차트 0.6.0 배포, microk8s desktop/desktop1). 이미지 빌드·푸시 → `helm upgrade` 0.5.0→0.6.0(토큰 Secret 자동 생성·split-brain 가드·CRD 무변·파드 健全), 그리고: **C5** 인증 wake 경로(controller→agent 401 없이 패킷 송신, Off→Booting), **C3** Ready 시 `CapacityDrift` Event(선언 4코어/8Gi vs 실제 20코어/62Gi) + 라벨 적용, **C1** spurious cordon 없음, **A2** 수동 shutdown→`NodeLost`+grace 1분→Ready→Off 모두 관측. C2/C4/C6/A1 은 단위 테스트(155) 커버, scale-down 파괴 경로는 M5 E2E #3(0.5.0) 기검증.
  - **WoL 하드웨어 한계 발견**: desktop1(RTL8125B)은 **long-off WoL 불안정**(short-off OK / 2일 off 실패, ARP incomplete=링크 down). 전수 점검 결과 ASPM(lspci로 Disabled 확인)/EEE/wakeup 전부 정상이라 원인은 장시간 S5 링크 down — **스위치 green-ethernet 1순위 의심**(이전 ErP 가설은 short-off 성공으로 폐기). ONP는 boot-timeout→Failed 로 안전 처리 — Phase 2 boot-retry/backoff + IPMI provider 가치를 실증.

### M5.7 — always-on 노드 보호 (차트 0.6.1)

**왜**: `onp.io/always-on` 은 차트가 컨트롤러·wol-agent 를 고정하는 데만 쓰였고, 컨트롤러 자신은 이 라벨을 몰랐다. always-on 노드 위에 Machine 을 잘못 선언하면 ONP 가 자기(와 컨트롤 플레인)를 drain·종료할 수 있었다. 또 `leaderElect: false` 인데 RollingUpdate 라 업그레이드 때마다 컨트롤러 두 개가 몇 초씩 동시에 active 였다(split-brain 창).

- [x] **always-on drain 거부** — 수동 drain-now 와 자동 scale-down 이 만나는 유일한 관문 `startDraining` 에서, 백킹 Node 가 `onp.io/always-on=true` 면 Ready 유지 + drain-now 제거 + `DrainRefused` Warning Event. cordon·eviction 없음.
- [x] **scale-down 제외** — always-on 노드는 Node `do-not-disrupt` 처럼 empty 타이머를 시작하지 않는다. 거부된 drain 을 scale-down 이 계속 재요청하는 루프 방지.
- [x] **Recreate 롤아웃** — `controller.leaderElect: false` 면 Deployment strategy 를 `Recreate` 로 렌더(구 파드 종료 후 신 파드 시작).
  - **Helm 4 업그레이드 주의**: Helm 4 는 server-side apply 라, 0.6.0 이하에서 올리면 apiserver 가 기본값으로 채운 `strategy.rollingUpdate`(소유자 없음)가 남아 `rollingUpdate: Forbidden ... 'Recreate'` 로 실패한다(템플릿에 `rollingUpdate: null` 을 넣어도 동일). 업그레이드 전에 한 번만 `kubectl -n onp-system patch deploy onp-controller --type=json -p '[{"op":"remove","path":"/spec/strategy/rollingUpdate"},{"op":"replace","path":"/spec/strategy/type","value":"Recreate"}]'`. strategy 는 파드 템플릿 밖이라 롤아웃을 일으키지 않는다. 신규 설치·Helm 3 업그레이드는 해당 없음.
- [x] **검증** — 실클러스터 배포 (2026-10-04, `helm upgrade` 0.6.0→0.6.1, 위 1회 패치 후). 컨트롤러·wol-agent 0.6.1 이 always-on 노드(desktop1)에서 Running, strategy `Recreate`, 에러 로그 없음. 거부 경로 자체는 단위 테스트로 커버(가드 제거 시 두 테스트 실패 확인) — always-on 노드를 실제로 drain 시도하는 라이브 검증은 하지 않는다.

### M5.8 — drain 완료 판정 + Booting 중 PowerOn 재전송 (차트 0.6.2)

**왜**: on-demand 노드(desktop) 실하드웨어 전원 사이클(2026-10-05)에서 두 결함이 드러났다. ① eviction 이 받아들여지는 순간 종료 중(Terminating) 파드를 워크로드에서 빼서, `Draining`·`DrainSucceeded`·전원 차단이 같은 초에 일어났다 — 파드의 graceful 종료(preStop, `terminationGracePeriodSeconds`)를 기다리지 않고 OS 를 내림. ② `ShuttingDown → Off` 는 Node NotReady(=kubelet 정지) 시점이라 OS 종료 완료보다 앞선다. Pending 파드 때문에 scale-up 이 Off 직후(+60초) 깨웠고, 아직 S5 에 못 들어간 보드가 매직 패킷을 버려 boot-timeout(10분) → `Failed` 로 끝났다.

- [x] **drain 이 종료 중 파드를 기다림** — `isWorkload` 가 Terminating 파드도 노드를 차지하는 것으로 센다(`kubectl drain` 의 wait-for-delete 와 같은 의미). `isDrainable` 은 이미 종료 중인 파드를 다시 evict 하지 않는다. 영영 안 사라지면 기존 drain timeout → `Failed` + uncordon 이 backstop. scale-down 의 empty 판정도 같은 정의를 써서 파드가 실제로 사라진 뒤에 타이머를 시작한다.
- [x] **Booting 중 PowerOn 재전송** — Node 가 아직 Ready 가 아니면 `BootStartTime` 뒤 첫 폴링 간격(15초)이 지난 시점부터 Booting reconcile 이 돌 때마다 `PowerOn` 을 다시 보낸다. 마지막으로 보낸 시각은 보지 않으므로 15초 requeue 말고 Node 이벤트로 도는 reconcile 도 명령을 보낸다(Node 가 등록된 wake 한 번에 4~6번, 등록 순간에는 21~50ms 간격으로 두세 번). 켜진 보드에 power-on 은 no-op 이라 안전, CRD 변경 없음. `Failed` 이후 재시도는 여전히 Phase 2.
- [x] **검증** — 실하드웨어 (2026-10-05, 차트 0.6.2, desktop 이 S5 로 ~40분 꺼진 뒤 `Failed → Off` 복구 + wake-now). 08:23:48 첫 `PowerOn` → 08:24:03·08:24:18 재전송(15초 간격) → 08:24:20 Node Ready + `Uncordoned`. 재전송은 부팅 중 무해함을 확인(이번엔 첫 패킷으로 깨어남). drain 대기 수정은 단위 테스트로 커버, 실하드웨어 drain 은 다음 전원 사이클에서 확인.
- [x] **drain 대기 실하드웨어 확인** (2026-10-05) — drain-now → 기존 decode 파드가 09:03:48 에 사라진 뒤 09:03:56 `DrainSucceeded`(0.6.1 에선 eviction 과 같은 초). Off 7초 뒤 자동 wake 의 첫 패킷은 버려졌고(부팅 89초, 정상 32초) 15초 간격 재전송으로 `Failed` 없이 Ready.

### M5.9 — 전수 점검 안전 수정 (차트 0.6.3)

**왜**: 0.6.2 검증 중 scale-down binding 버그를 찾은 뒤 코드 전체를 4개 영역으로 나눠 점검했다(2026-10-05). 안전 그룹(엉뚱한 노드를 끄거나 minNodes·maxConcurrent·always-on 보장이 깨지는 경로)을 먼저 고친다. 상태 고착(0.6.4), fit 정확도(0.7.0), 관측성·잡음은 뒤 릴리스.

- [x] **binding 반응** — scale-down Pod predicate 가 파드의 노드 배정(nodeName "" → X) update 를 받는다. 배정 직전에 찍힌 `emptySince` 가 남아 실제로 몇 초만 빈 노드가 drain 되던 경로를 막음.
- [x] **가드를 최신 상태로** — scale-down 이 트리거 직전 풀·멤버·자기 자신을 `mgr.GetAPIReader()` 로 다시 읽고 cooldown·minNodes·maxConcurrent 를 평가. 연달아 트리거된 같은 풀의 Machine 둘이 캐시 지연으로 둘 다 drain 되던 경로를 막음.
- [x] **nodeName 불변 + 중복 정지** — CRD CEL `self == oldSelf`. 같은 Node 를 가리키는 Machine 이 둘 이상이면 모든 전원 동작 정지 + `DuplicateNode` Event.
- [x] **always-on 전 구간** — drain 매 패스 재확인(걸리면 중단·uncordon·Ready), shutdown-agent DaemonSet nodeAffinity `onp.io/always-on NotIn ["true"]`, template/Machine 라벨로 `onp.io/always-on` 을 쓰지 못함(`ReservedLabel` Event).
- [x] **Off 확정 조건** — Node Ready 의 `lastTransitionTime` 이 `shutdownStartTime` 이후일 때만 Off. 그 전부터 NotReady 면 shutdown timeout 후 `Failed`.
- [x] **shutdown-agent 회차 멱등** — `sync.Once`(프로세스 수명) 대신 `shutdownStartTime` 회차당 한 번. 호스트 부팅 시각이 요청보다 뒤면 다시 끄지 않음(`PowerOffSkipped`).
- [x] **cordon 후 대기 + API 확인** — 새로 cordon 한 패스는 판정 없이 한 폴링 대기, ShuttingDown 직전 노드 파드를 API 로 재확인. (대기는 실제로 지켜지지 않았다 — M5.13 에서 수정.)
- [x] **설계 원칙** — CLAUDE.md 에 SRP/OCP 추가. 안전 판정 함수는 `internal/controller/guards.go` 로 모음.
- **업그레이드**: Machine CRD 가 바뀌었으므로 `kubectl apply -f charts/onp/crds/` 후 `helm upgrade` (Helm 은 crds/ 를 업그레이드하지 않음).
- [x] **검증** — 실클러스터 배포 (2026-10-06, CRD apply → `helm upgrade` 0.6.2→0.6.3). `desktop` Machine 의 nodeName 변경 dry-run 이 `nodeName is immutable` 로 거부됨, shutdown-agent DaemonSet 에 always-on 제외 affinity 반영, 세 컴포넌트 0.6.3 Running·에러 로그 없음. 각 수정은 단위 테스트로 커버(수정을 되돌리면 해당 테스트가 실패함을 확인). 전원 사이클로 하는 실하드웨어 확인은 하지 않음.

### M5.10 — 상태 고착·잘못된 상태 수정 (차트 0.6.4)

**왜**: 전수 점검(M5.9)의 두 번째 그룹. 사람이 손대기 전까지 Machine 이 잘못된 상태에 머물거나, 실제와 다른 상태를 보고하던 경로.

- [x] **template 거절 시 Booting 고착** — Ready 전환을 `promoteToReady`, 실패를 `failBoot` 로 분리. API 가 template 을 Invalid 로 거절하면 `TemplateRejected` 로 Failed, 그 밖의 오류도 boot-timeout 이 지나면 Failed. taint 는 key+effect 로 병합(`mergeTaint`)해 값 변경이 중복 taint 로 거절되지 않음.
- [x] **Off 인데 노드가 켜짐** — 전원 명령 없이 `Ready` 로 편입(`Adopted`). 이미 켜진 노드에 Machine 을 만들 때 wake-now 가 더는 필요 없음.
- [x] **wake 요청 잔존** — boot 실패 시 wake-now 제거. power-on 이 실패 중인 Off Machine 은 in-flight 로 보지 않아 다른 Machine 이 파드를 받을 수 있음.
- [x] **연쇄 wake** — Ready 후 `readySettle`(2분) 안의 fit Machine 은 in-flight 로 본다.
- [x] **minNodes / maxNodes 집계** — 하한은 Ready 만, 상한은 Node 가 켜져 있는 Failed 도 센다.
- [x] **scale-down watch** — NodePool spec 변경·Node 예외(do-not-disrupt, always-on) 변경에 반응. 공용 매퍼는 `mapping.go`.
- [x] **풀 충돌** — 정렬로 결정적, drain 은 force 없이 최단 timeout, template 은 Machine 라벨만, scale-up 후보에서 제외.
- [x] **검증** — 실클러스터 배포 (2026-10-06, `helm upgrade` 0.6.3→0.6.4, CRD 무변). 세 컴포넌트 0.6.4 Running, `desktop` Ready 유지, 에러 로그 없음. 각 수정은 단위 테스트로 커버(되돌리면 해당 테스트 실패 확인).

### M5.11 — fit 정확도 (차트 0.7.0)

**왜**: 전수 점검(M5.9)의 세 번째 그룹. 가상 노드(꺼진 Machine 이 켜졌을 때의 모습)가 실제 노드와 달라, 깨워야 할 때 안 깨우거나 쓸모없이 깨웠다.

- [x] **판정을 Predicate 목록으로** — `scheduler.Fit` 의 세 검사를 `defaultPredicates` 로 분리, 호출 측이 extra Predicate 를 넘긴다(동작 변경 없는 리팩터링). 새 조건은 판정 함수 추가로 끝난다.
- [x] **실제 Node 에서 출발** — 라벨(`kubernetes.io/os`·`arch`·hostname·GFD/NFD) 위에 template·Machine 라벨, 운영자 cordon·taint 유지(`node.kubernetes.io/*` 와 ONP cordon 제외). cordon 판정 `schedulable` 을 기본 Predicate 로 추가.
- [x] **용량** — 기본 자원은 spec 과 마지막 보고 allocatable 중 작은 값, 선언된 확장 자원은 상한 없음, 미선언 자원은 Node 값, 배정된 채 남은 파드의 요청량을 뺌(종료 중 파드 제외). CapacityDrift 는 Allocatable 과 비교.
- [x] **PV node affinity** — `scheduler.VolumeNodeAffinity`. PVC·PV 는 APIReader 로 get 만(RBAC get 추가, list/watch 없음).
- [x] **검증** — 실클러스터 배포 (2026-10-06, `helm upgrade` 0.6.4→0.7.0, CRD 무변, ClusterRole 갱신). 세 컴포넌트 0.7.0 Running, `desktop` Ready 유지, 에러 로그 없음. 각 판정은 단위 테스트로 커버(되돌리면 해당 테스트 실패 확인). 참고: 검증 클러스터의 kube-apiserver 는 `--authorization-mode=AlwaysAllow` 라 RBAC 가 강제되지 않는다 — 차트 ClusterRole 은 생성된 `config/rbac/role.yaml` 과 rules 가 같음을 확인하는 것으로 갈음.

### M5.12 — 관측성·보안·잡음 (차트 0.7.1)

**왜**: 전수 점검(M5.9)의 마지막 그룹. 운영자가 상황을 잘못 읽게 만들거나, 인증·권한이 조용히 느슨해지던 경로.

- [x] **wol-agent 토큰** — 양쪽 `strings.TrimSpace`, `--require-token`(차트는 auth 켜짐일 때 전달) 으로 빈 토큰이면 기동 거부. `helm template`·Argo CD 는 lookup 이 안 돼 렌더링마다 토큰을 새로 만들므로 `existingSecret` 을 쓰라는 주석.
- [x] **RBAC 축소** — machines·nodes 는 get/list/watch/patch, nodepools 는 get/list/watch(쓰지 않던 `update` 제거). status 권한은 그대로.
- [x] **보류 Event 반복** — `ScaleDownBlocked`·`PoolConflict` 는 보류가 시작·변경될 때만. client-go spam filter 가 객체 단위로 예산을 세서 이후 Draining·PoweredOff Event 가 버려지던 경로. (M5.22 에서 보류가 이어지는 동안 5분마다 다시 나도록 바꿨다.)
- [x] **power-off 실패·잘못된 MAC** — shutdown-agent `PowerOffFailed` Event, wol-agent 는 6바이트가 아닌 MAC 에 400(502 아님), CRD `macAddress` 패턴 검증.
- [x] **`onp_nodes_total`** — 풀 × 6개 상태 0 포함, 풀 충돌은 `<conflict>`.
- [x] **drain timeout 메시지·cordon 마커** — 실제로 uncordon 했을 때만 "uncordoned", schedulable 노드의 남은 마커 정리.
- [x] **do-not-disrupt 계약** — DaemonSet·static Pod 의 어노테이션도 노드를 지킨다(`keepsNodeOn`). 잘못된 machineSelector 는 `InvalidSelector` Event 후 멈춤.
- **하지 않은 것**: drain 도중 Machine 을 지우면 ONP cordon 이 남는다. finalizer 로 막을 수 있지만 컨트롤러가 없을 때 Machine 삭제가 막히는 비용이 있어 보류 — Machine 을 지우기 전에 Draining/ShuttingDown 이 아닌지 확인한다.
- **업그레이드**: Machine CRD 가 바뀌었다(macAddress 패턴). `kubectl apply -f charts/onp/crds/` 후 `helm upgrade`.
- [x] **검증** — 실클러스터 배포 (2026-10-06, CRD apply → `helm upgrade` 0.7.0→0.7.1). wol-agent 가 `--require-token` 으로 기동, EUI-64 MAC 으로 Machine 생성 dry-run 이 CRD 패턴에 거부, `onp_nodes_total` 이 `on-demand` 풀의 6개 상태를 0 포함해 노출, `desktop` Ready 유지·에러 없음. 각 수정은 단위 테스트로 커버(되돌리면 해당 테스트 실패 확인).

### M5.13 — cordon 후 대기 (차트 0.7.2)

**왜**: drain 은 cordon 뒤 한 폴링(10초)을 기다린 다음 evict·빈 노드 판정을 해야 하는데(M5.9), 실제로는 기다리지 않았다. 2026-12-05 실클러스터 scale-down 에서 Machine 의 `drainStartTime` 과 `shutdownStartTime` 이 같은 초(06:03:06Z)로 찍혀 발견. 원인: Node watch 에 predicate 가 없어 cordon 패치 자체가 Machine 을 즉시 다시 재조정했고, 그 패스는 "이미 cordon 됨" 이라 대기를 건너뛰었다. 운영자가 미리 cordon 한 노드는 원래부터 대기가 없었다.

- [x] **시각으로 대기** — `cordonSettleWait`: `drainStartTime` 부터 `drainPollInterval` 이 지나기 전에는 evict 도 빈 노드 판정도 하지 않는다. 이벤트 순서가 아니라 시각으로 지키므로 어떤 이벤트가 재조정을 앞당겨도, 미리 cordon 된 노드에도 적용된다.
- **한계**: 기준이 cordon 시각이 아니라 `drainStartTime` 이라, cordon 패치가 10초 넘게 실패하다 늦게 성공하면 대기가 그만큼 줄어든다(완전히 막으려면 새 status 필드가 필요). `drain.timeoutSeconds` 가 10 미만이면 빈 노드도 대기 중 timeout 으로 `Failed` — 문서에 10초 이상 권장만 적고 CRD 최소값은 그대로.
- **업그레이드**: CRD 무변. `helm upgrade` 만.

### M5.14 — 꺼진 노드의 Node 객체 삭제 opt-in (차트 0.8.0, 0.8.1)

**왜**: 꺼진 노드가 `NotReady,SchedulingDisabled` 로, 그 DaemonSet 파드가 `Running` 으로 굳어 `kubectl` 에 남는다. EKS 노드 그룹처럼 꺼지면 사라지고 깨우면 다시 나타나기를 원했다. 사전 실험(2026-12-05, 0.7.2 에서 Node 를 손으로 삭제): PodGC 가 약 40초 뒤 파드 정리, calico 가 약 4분 뒤 IP 블록 회수, 부팅 때 kubelet 이 새 UID 로 재등록, Node 없이도 hostname·capacity 로 fit 통과. 수동 라벨 `nvidia.com/gpu.deploy.driver=pre-installed` 는 gpu-operator 가 `true` 로 덮어써 손으로 복원.

- [x] **API (additive)** — NodePool `spec.nodeRetention: Retain | Delete`(기본 Retain), Machine `status.lastNode`(라벨, 수명주기 taint 를 뺀 taint, allocatable, DaemonSet 요청량), `status.powerOffTime`(ONP 의 Off 확정 시각, 다음 Ready 에 지움).
- [x] **삭제** — `deletableNode`(판정)·`releaseNode`(동작). ONP 가 끈 Off(reason `PoweredOff` + `status.powerOffTime`)에서만, `reconcileOff` 첫 단계·전원 켜기보다 먼저. `powerOffTime` 뒤에 생성됐거나 kubelet heartbeat 가 있는 Node(사람이 다시 켠 호스트)는 지우지 않고 adopt 를 기다린다(`kubeletSeenSince`). 스냅샷 저장 뒤에만, UID·resourceVersion precondition. NodeLost·Failed·Retain·풀 미특정·Ready Node 는 지우지 않음. 운영자 신호(마커 없는 cordon, do-not-disrupt, always-on)면 `NodeRetained`, 삭제 실패면 `NodeDeleteFailed` 후 Node 유지(wake 는 진행), 삭제하면 `NodeDeleted`.
- [x] **Conflict 재시도 (0.8.1)** — 삭제가 resourceVersion 충돌이면 실패가 아니다. node controller 의 NotReady 갱신과 같은 순간이라 실클러스터 두 Off 모두 `NodeDeleteFailed` 직후 `NodeDeleted` 가 났다. 경고 없이 `RequeueAfter` 1초로 다시 판정(스냅샷도 새로)·삭제하고, 같은 reconcile 의 wake 는 막지 않는다.
- [x] **fit** — Node 가 없으면 스냅샷이 Node 자리에 들어가 기존 `nodeForMachine`·`syntheticAllocatable` 규칙을 그대로 탄다. PodGC 전 DS 파드는 요청량을 두 번 세지 않음(자원별 큰 값).
- [x] **RBAC** — 컨트롤러 `nodes` delete.
- **한계**: 새 메트릭 없음(Event 로만). Node Lease 로 꺼짐을 한 번 더 확인하지 않음(ShuttingDown 의 NotReady 전이만 믿음). 지연 삭제 같은 enum 값 없음. 스냅샷은 마지막으로 끈 시점의 사실이라 그 뒤 바뀐 하드웨어는 다음 부팅 전까지 fit 에 반영되지 않음. 운영자 소유 라벨은 Node 와 함께 사라지므로 `Machine.spec.labels`·template 에 선언해야 함(ONP 는 Ready 때 다른 값도 덮어쓴다).
- **업그레이드**: Machine·NodePool CRD 가 바뀌었다. `kubectl apply -f charts/onp/crds/` 후 `helm upgrade`. 기존 풀은 `Retain` 기본이라 동작이 바뀌지 않는다. 켜려면 해당 NodePool 에 `nodeRetention: Delete`. 업그레이드 전에 이미 Off 였던 Machine 은 `powerOffTime` 이 없어 그 Node 를 지우지 않는다 — 다음 ONP power-off 부터 적용.
- [x] **검증 (2026-12-05, microk8s desktop, 0.8.0)** — Delete 풀 두 사이클. Off 확정 0~1초 뒤 `NodeDeleted`, DS 파드 43~48초 뒤 소멸. Node 가 없는 상태에서 스냅샷 라벨(GFD `gpu.product`·`gpu.machine`)과 `nvidia.com/gpu: 1` 로 깨우기 → 31초 뒤 재등록·Ready → 60초 뒤 GPU 바인딩. Machine.spec.labels 의 `gpu.deploy.driver=pre-installed` 가 Ready 와 같은 초에 붙고 gpu-operator 뒤에도 유지(Ready 후 약 4분 관찰). 두 Off 모두 첫 삭제가 Conflict → 0.8.1 에서 경고 제거.
- [x] **검증 (2026-12-06, microk8s desktop, 0.8.1)** — `helm upgrade` 만으로 배포(revision 25, CRD·RBAC 무변). Delete 풀 한 사이클: 05:33:38Z 테스트 파드로 wake → 05:34:11Z Node 재등록·Ready → 05:44:44Z Draining → 05:45:34Z Off → 05:45:35Z `NodeDeleted`. 검증 구간 Event 에 `NodeDeleteFailed` 0건, Node 삭제 약 47초 뒤 DaemonSet 파드 소멸. `status.lastNode.time` 이 05:45:34 → 05:45:35 로 두 번 기록된 것이 관측됐다(0.8.1 은 Conflict 를 로그·Event 로 남기지 않아 어느 경로였는지 직접 증거는 없음). 같은 날 04:30Z 무렵 운영 판단으로 Machine `desktop` 의 `spec.labels` 에서 `nvidia.com/gpu.deploy.driver` 선언을 뺐다. gpu-operator 가 이 라벨을 `true` 로 붙여도 driver DaemonSet 은 생기지 않았고 GPU 는 정상이었다(이 사이클의 GPU 파드에서 `nvidia-smi` 성공).
- [ ] **검증 (남음)** — NodeLost 에서 Node 보존, 운영자 cordon Node 보존 + `NodeRetained`, 손으로 켠 호스트 보존(`kubeletSeenSince`), Retain 풀 동작 불변, Node 없는 상태에서 수동 `wake-now`.

### M5.15 — NotReady 노드와 scale-down·가드 신선도 (차트 0.8.2)

**왜**: 0.8.1 이후 코드 전수 점검(2026-12-06)에서 찾은 것 가운데 테스트로 재현된 것. 바깥에서 꺼진 빈 노드를 scale-down 이 drain 해 `Failed` 로 굳히고, minNodes 하한이 그런 노드를 켜진 노드로 셌다. scale-up 가드는 scale-down(M5.9)과 달리 아직 캐시로 판정했다.

- [x] **NotReady 노드는 노드 손실 경로로** — scale-down 은 Node 가 NotReady 인 Ready Machine 의 빈 노드 타이머를 멈추고 drain-now 를 달지 않는다(트리거 직전 API 로 다시 확인). Node 의 Ready 전환이 scale-down 을 다시 깨운다. `reconcileReady` 는 노드 손실 판정을 drain-now 보다 먼저 한다: 이미 꺼진 노드를 drain 하면 power-off 를 확인할 수 없어 shutdown timeout 뒤 `Failed` 였다. grace 안에 Node 가 돌아오면 남은 drain-now 로 drain 이 시작되고, `Off` 까지 가면 drain-now 는 지워진다(다시 켜졌을 때 곧바로 drain 되지 않음). 이 순서는 M5.0(A2)에서 "drain 이 요청된 노드의 NotReady 는 예상된 것" 으로 정했지만, Ready 상태에서는 drain 이 아직 시작 전이라 ONP 때문에 NotReady 가 될 일이 없다.
- [x] **minNodes 하한은 Node 까지 Ready 인 멤버만** — `keepsPoolFloor`. 멤버의 Node 는 풀·멤버처럼 API 에서 읽는다(`membersWithReadyNode`).
- [x] **scale-up 가드를 최신 상태로** — 후보를 고른 뒤 그 풀·멤버를 API 로 다시 읽어 maxNodes·cooldown.scaleUp 를 재판정한다(`freshWakeHold`, scale-down 의 `freshPoolState` 공유). 후보가 있을 때만 읽는다.
- [x] **Ready 전환 쓰기 충돌** — `promoteToReady` 의 status 쓰기가 Conflict 면 API 의 최신 Machine 으로 다시 쓴다(`commitStatus`). scale-up latency 는 한 번만 관측, `Uncordoned` Event 도 잃지 않는다.
- [x] **깨운 노드의 정착 시간** — scale-down 도 Ready 후 `readySettle`(2분) 동안은 빈 노드 타이머를 시작하지 않는다. scale-up 과 같은 상수·기준(Ready condition 의 `lastTransitionTime`, `settleRemaining`).
- [x] **문서** — README·`docs/e2e`: `nodeRetention: Delete` 풀이면 `onp.io/managed` 를 template/Machine 라벨에도 적을 것(Node 와 함께 지워져 shutdown-agent 가 안 뜨면 다음 scale-down 이 `Failed`).
- **동작 변화**: 깨운 노드의 자동 scale-down 이 Ready 뒤 최대 2분 늦어진다. NotReady 노드에 단 수동 drain-now 는 drain 대신 노드 손실 경로를 탄다.
- **하지 않은 것**: kubelet graceful shutdown 의 heartbeat 와 `kubeletSeenSince`, Off 확정의 시계 차이(실측 전).
- **업그레이드**: CRD·RBAC 무변. `helm upgrade` 만.
- [x] **검증 (2026-12-08, 실클러스터, 0.8.2)** — 전원 사이클 1회. `wake-now` 뒤 약 30초에 Ready. Ready 전이 15:10:22Z 의 정확히 2분 뒤인 15:12:22Z 에 빈 노드 타이머(`emptySince`) 시작, consolidateAfter 10분 뒤 15:22:22Z 에 drain, 15:23:20Z 에 `Off`, 같은 초에 Node 삭제, 이후 5분 넘게 재등록 없음. Ready 직후 Node 가 10초 동안 NotReady 였지만 노드 손실 grace 안에서 흡수됐다(drain·`Off` 없음).
- [ ] **검증 (남음)** — 바깥에서 끈 빈 노드가 `NodeLost` 로 `Off`. 노드에서 종료 명령을 실행할 권한이 없어 실행하지 못했다.

### M5.16 — Argo CD 배포와 CRD prune 방지 (차트 0.8.2)

**왜**: 2026-12-07 검증 클러스터의 배포가 Helm 릴리스에서 Argo CD Application(automated prune·selfHeal, 차트를 Git 리비전으로 고정)으로 바뀌었다. CRD 도 Argo CD 가 sync 하므로, CRD 파일이 빠진 리비전으로 올리면 CRD 가 prune 되고 Machine·NodePool 이 모두 지워진다.

- [x] **CRD 에 `argocd.argoproj.io/sync-options: Prune=false`** — Machine·NodePool 타입의 `+kubebuilder:metadata:annotations` 마커로 생성한다(재생성해도 유지). 스키마는 그대로.
- [x] **`make manifests` 가 차트 사본까지 갱신** — `config/crd/bases` 를 `charts/onp/crds` 로 복사한다. 손 복사를 없애 두 경로가 갈라지지 않게.
- [x] **문서** — `docs/e2e`: Argo CD 로 배포한 클러스터의 절차(버전 올리기, 머지 전 리비전 시험, 자동 동기화 끄기와 원복, 깨우지 않는 토큰 확인). README: Argo CD 면 CRD 가 prune 되지 않는다는 설명.
- **업그레이드**: CRD 는 어노테이션만 추가, RBAC·바이너리 무변(이미지 재빌드 없음). Argo CD 로 배포한 클러스터는 `helm upgrade` 를 쓰지 않고 Application 의 `targetRevision` 을 올린다. 검증 클러스터의 Application 은 상위 앱(app-of-apps) 밖이라 `targetRevision` 변경을 머지한 뒤 `kubectl apply` 로 적용한다. 절차는 `docs/e2e/README.md`. 2026-12-10 부터는 검증 클러스터의 Application 이 상위 앱 안에 있어 머지만으로 반영된다.
- [x] **검증** — 2026-12-08, 리비전 `ce80701`(v0.8.2)로 sync 뒤 `machines.onp.io`·`nodepools.onp.io` 모두 `Prune=false` 확인, CRD generation·워크로드 무변.

### M5.17 — 켜기가 계속 실패하는 Machine 의 maxNodes 자리 (차트 0.8.3)

**왜**: M5.15 에서 미룬 것. power-on 요청이 에러(wol-agent 다운·도달 불가, 토큰 불일치 401, agent 의 UDP 송신 실패 502, `power.wol` 없음)로 실패하는 Machine 은 `Off`·wake-now 로 끝없이 재시도했고, wake-now 가 있는 `Off` 는 `maxNodes` 자리로 세어져 같은 풀의 멀쩡한 Machine 을 깨우지 못했다(`ScaleUpBlocked`). 자리에서 빼기만 하면 agent 가 살아날 때 두 노드가 함께 켜져 상한을 넘고, 실패 즉시 wake-now 를 지우면 응답만 실패하고 실제로 켜진 노드가 잠시 상한에서 빠진다.

- [x] **재시도 한도** — 컨트롤러 플래그 `--power-on-retry-timeout`(차트 `controller.powerOnRetryTimeout`, 기본 30분). 이번 깨우기의 첫 실패부터 한도가 지나도 실패하면 `Failed`, wake-now 제거, `Ready=False`·`PowerOnSucceeded=False` reason `PowerOnTimeout`, Warning Event `PowerOnTimeout`(메시지에 마지막 에러). 한도 전에는 지금처럼 재시도하고 자리를 잡는다. 0 이하 값은 시작 시 에러.
- [x] **`Failed` 뒤 자리** — 에러 응답에도 패킷은 나갔거나 사람이 켰을 수 있어, `Failed`(reason `PowerOnTimeout`) 시각부터 boot timeout 동안은 Node 가 NotReady 여도 자리로 센다(`failedWakeHoldUntil`). 막힌 파드는 창이 끝나는 시각에 다시 판단한다. 창 뒤에는 Node 가 Ready 일 때만 센다. scale-up 이 `--boot-timeout` 값을 받는다.
- [x] **기준 시각** — `PowerOnSucceeded=False`(reason `PowerOnFailed`)의 `lastTransitionTime`. 새 status 필드 없이. 성공·한도 초과·wake-now 철회·Node Ready(adopt 포함)·`Off` 진입(NodeLost, 전원 끔)에서 실패 기록을 닫아, 이전 깨우기의 실패가 다음 깨우기의 한도에 섞이지 않는다. 판정은 `power_on_failure.go` 의 `powerOnRetryExpired`.
- [x] **재시도 간격** — 실패 뒤 에러 backoff(최대 약 16분) 대신 15초, 남은 시간이 더 짧으면 그만큼 뒤에 다시 시도해 한도 판정이 늦지 않다.
- [x] **`ScaleUpBlocked` 메시지** — 실패 중인 깨우기로 자리를 잡은 Machine 이름을 붙인다.
- **동작 변화**: power-on 에러 뒤 재시도가 지수 backoff 에서 15초 간격으로 바뀐다(`onp_power_on_total{result="error"}` 가 더 자주 오른다). 실패를 reconcile error 대신 예약된 재시도로 돌려주므로 `controller_runtime_reconcile_errors_total` 은 더 오르지 않는다(Event·`onp_power_on_total`·로그로 남는다). 켜기가 계속 실패하는 Machine 대신 다른 Machine 이 깨워지기까지 최대 한도 + boot timeout(기본 40분). `--power-on-retry-timeout` 이 0 이하이면 컨트롤러가 시작하지 않는다. boot timeout 으로 `Failed` 가 된 Machine 의 Ready condition `lastTransitionTime` 이 실패 시각으로 바뀐다.
- **하지 않은 것**: boot timeout 으로 `Failed` 가 된 뒤 Node 가 늦게 Ready 가 되는 경우(같은 모양으로 상한을 넘을 수 있었다. M5.18 에서 같은 창을 두어 닫았다). provider 미등록·`CanPowerOn=false` 인 Machine(재시도 없이 wake-now 를 남겨 자리를 잡았다. M5.19 에서 같은 한도에 태워 닫았다). `Failed` 를 일정 시간 뒤 `Off` 로 되돌리는 자동 복구(Phase 2).
- **업그레이드**: CRD·RBAC 무변. 컨트롤러 인자 하나 추가라 `helm upgrade`(Argo CD 면 `targetRevision`)만. 0.8.2 는 `PowerOnSucceeded=False`(reason `PowerOnFailed`)를 켜기가 성공할 때만 지웠다. 그 condition 이 남은 `Off` Machine 에 0.8.3 의 첫 reconcile 때 wake-now 가 붙어 있으면 0.8.3 은 그것을 이번 깨우기의 실패로 읽는다. condition 의 `lastTransitionTime` 이 한도보다 오래됐고 그 켜기가 한 번 더 실패하면 한도를 기다리지 않고 곧바로 `Failed` 가 된다. 첫 reconcile 때 wake-now 가 없으면 condition 이 지워져 문제없다. 업그레이드 전에 `kubectl get machines -o json | jq -r '.items[] | select(.status.state=="Off") | .metadata.name as $n | .status.conditions // [] | to_entries[] | select(.value.type=="PowerOnSucceeded" and .value.reason=="PowerOnFailed") | "\($n) \(.key) \(.value.lastTransitionTime)"'` 로 찾는다(이름, condition 위치, 시각). 나오면 업그레이드 직전에 그 condition 을 지운다: `kubectl patch machine <이름> --subresource=status --type=json -p '[{"op":"test","path":"/status/conditions/<위치>/type","value":"PowerOnSucceeded"},{"op":"remove","path":"/status/conditions/<위치>"}]'`. 그 사이 0.8.2 가 다시 실패해 condition 을 새로 쓰면 시각이 그때라 한도는 거기서부터 센다.
- [x] **검증 (2026-12-21, 실클러스터, 0.8.5, 컨트롤러 인자 기본값)** — 방법은 위 계획과 다르다. agent·토큰·컨트롤러 인자는 건드리지 않고, CRD 의 MAC 패턴은 통과하지만 wol-agent 가 400 으로 거절하는 값(구분자를 섞은 MAC)을 가진 시험용 Machine `onp-test-m517` 을 maxNodes=1 풀에 더했다. 풀의 관리 노드에 맞는 파드를 만들자 scale-up 이 시험 Machine 을 골랐다(capacity 가 작아 먼저 뽑혔다). 켜기 시도는 30분 동안 122번이었고, 연속 간격 121개 가운데 119개가 15.00~15.08초였다. 마지막 간격은 한도에 맞춰 12.8초로 줄었다. 첫 실패 0.008초 뒤에 한 번 더 시도했다(첫 실패가 condition 을 새로 쓰면서 reconcile 이 곧바로 한 번 더 돈 것으로 추정한다. 확인하지 않았다). 첫 실패에서 정확히 30분 뒤 `Failed`(`Ready=False/PowerOnTimeout`, `PowerOnSucceeded=False/PowerOnTimeout`)가 되고 0.011초 뒤 wake-now 가 사라졌다. `PowerOnSucceeded` 의 `lastTransitionTime` 은 `Failed` 가 될 때까지 첫 실패 시각 그대로였다. 한도 전 막힌 파드의 `ScaleUpBlocked` 에 `Machine(s) onp-test-m517 hold a slot while their power-on keeps failing` 이 나왔고, 한도 뒤에는 `Machine "onp-test-m517" failed its wake and holds a slot until <Failed 시각 + 10분> ...`(M5.20 의 메시지)으로 바뀌었다. `Failed` 직후 만든 두 번째 파드에는 바뀐 메시지가 처음부터 나왔다. `Failed` 뒤 10분 동안 관리 노드는 깨워지지 않았고, 그 시각에서 0.071초 뒤에 깨워졌다. 약 29초 뒤 Ready, 파드 둘이 그 노드에 스케줄됐다. `controller_runtime_reconcile_errors_total` 은 네 컨트롤러 모두 0 그대로였고 `onp_power_on_total{result="error"}` 는 122 올랐다.
- **관찰되지 않은 것 (0.8.5)**: `PowerOnTimeout` Warning Event 가 API 서버에 나타나지 않았다. Event watch 는 그 시각 전후로 살아 있었다. `PowerOnFailed` 는 122번 시도 가운데 30번만 API 에 닿았다(처음 26번, 그 뒤 5분에 1번). M5.22 가 고친 문제와 같은 모양이다. 0.8.6 에서 다시 확인한 결과는 M5.22 의 검증에 적었다(2026-12-23).
- [ ] **검증 (남음)** — wol-agent 가 내려간 경우(connection refused)와 토큰 불일치(401) 경로. 짧은 `--power-on-retry-timeout`.

### M5.18 — boot timeout 으로 실패한 Machine 의 maxNodes 자리 (차트 0.8.4)

**왜**: M5.17 에서 결정 대기로 남긴 것. 깨운 Machine 이 boot timeout 안에 Ready 가 안 되어 `Failed`(reason `BootTimeout`)가 되면 Node 가 NotReady 라 곧바로 자리에서 빠졌고, scale-up 이 같은 풀의 다른 Machine 을 깨웠다. Booting 동안 power-on 을 계속 다시 보내므로, 마지막 패킷을 늦게 받았거나 POST 가 긴 호스트는 실패 뒤에 올라올 수 있다. 첫 Machine 의 Node 가 늦게 Ready 가 되면 켜진 노드가 `maxNodes` 를 넘었다. 사용자 결정: 구멍을 닫고, 그 대가로 다른 Machine 을 깨우는 것이 늦어지는 것은 받아들인다.

- [x] **같은 창** — `Failed`(reason `BootTimeout`) 시각부터 boot timeout 동안은 Node 가 NotReady 여도 자리로 센다. `PowerOnTimeout` 과 같은 규칙이라 판정 하나(`failedMidWake`)로 두 reason 을 묶었다. 막힌 파드는 창이 끝나는 시각에 다시 판단한다(0.8.3 의 `capRecheck` 그대로).
- [x] **그 밖의 `Failed`** — `ShutdownTimeout`·`TemplateRejected` 처럼 Node 가 켜진 채 실패한 Machine 은 지금처럼 Node 가 Ready 일 때만 센다.
- **동작 변화**: `maxNodes` 를 채운 풀에서 boot timeout 으로 실패한 Machine 대신 다른 Machine 이 깨워지기까지, Booting 이 된 때부터 boot timeout 한 번(기본 10분)이던 것이 두 번(기본 20분)이 된다. 켜기가 한도 직전까지 실패하다 받아들여진 뒤 Ready 가 안 되면 최대 한도 + boot timeout 두 번(기본 50분, 전에는 40분). `maxNodes` 가 없거나 그 자리 없이도 상한 아래인 풀은 바뀌지 않는다. 그 사이 파드에는 `ScaleUpBlocked`(상한 도달)가 나고, 메시지에 자리를 잡은 `Failed` Machine 이름은 아직 없다(M5.20 에서 넣었다).
- **하지 않은 것(남는 구멍)**: 창이 지난 뒤에 올라오는 노드. 마지막 power-on 뒤 boot timeout 이 지나서야 Ready 가 되거나, 창이 지난 뒤 사람이 켠 노드다. 그 노드는 그 사이 깨운 Machine 과 합쳐 상한을 넘긴다. 넘치는 수는 그렇게 늦게 올라온 `Failed` Machine 의 수다. `Failed` 는 종료 상태라 ONP 가 그 노드를 끄지 않으므로, 운영자가 그 Machine 을 풀 때까지 넘친 채로 남을 수 있다. 창을 무기한으로 두면 죽은 Machine 하나가 풀의 scale-up 을 영원히 막으므로 받아들인 위험이다. README 트러블슈팅에 손으로 켜기 전 확인을 적었다.
- **업그레이드**: CRD·RBAC·컨트롤러 인자 무변. 이미지와 차트 버전만(Argo CD 면 `targetRevision`). 0.8.3 부터 boot timeout 실패도 Ready condition `lastTransitionTime` 에 실패 시각을 찍으므로, 업그레이드 시점에 이미 `Failed`(reason `BootTimeout`)인 Machine 은 그 시각부터 창을 센다. 0.8.2 이하에서 실패한 Machine 은 시각이 실패보다 이를 수 있어 창이 더 짧거나 이미 지난 것으로 읽힌다(자리를 더 오래 잡지는 않는다).
- [x] **검증 (2026-12-21, 실클러스터, 0.8.5, 컨트롤러 인자 기본값)** — maxNodes=1 풀에 아무 기기도 쓰지 않는 MAC 의 시험용 Machine `onp-test-m518` 을 더해 `wake-now` 로 깨웠다. 파드는 둘을 차례로 썼다. 처음에는 관리 노드에만 맞는 파드(hostname selector)를 Pending 으로 두었고, Booting 중에 그것을 지우고 풀 selector 로 맞는 파드(시험 Machine 에도 들어맞는다)로 바꿨다. 깨운 지 10분 뒤 `BootTimeout` 으로 `Failed`, wake-now 제거. 그동안 매직 패킷 40개가 15초 간격으로 나갔다. `Failed` 뒤 창 안에서 막힌 파드(둘째 파드)의 `ScaleUpBlocked` 메시지에 시험 Machine 이름과 자리가 풀리는 시각(RFC3339 UTC, `Failed` 시각 + 10분)이 나왔다(M5.20). Event 객체 하나에 count 가 10까지 올랐다(60초마다). 창 안에서 관리 노드로는 패킷이 한 번도 나가지 않았다. 메시지가 댄 시각에서 0.054초 뒤에 관리 노드로 첫 패킷이 나갔고, 약 31초 뒤 Ready, 파드가 그 노드에 스케줄됐다. Booting 중인 Machine 에 들어맞는 둘째 파드는 그동안 `ScaleUpBlocked` 를 받지 않았다(진행 중인 깨우기로 처리). 들어맞지 않는 첫 파드는 이름 없는 메시지(`pool "<풀>" is at its maxNodes cap; not waking a node for this pod`)를 받았다.
- [ ] **검증 (남음)** — 창 안에 그 노드를 손으로 켜면 다른 Machine 을 깨우지 않는지. 짧은 `--boot-timeout`.

### M5.19 — 켤 수 없는 provider 의 깨우기 (차트 0.8.4)

**왜**: M5.17 에서 남긴 것. provider 가 컨트롤러에 등록되지 않았거나 `CanPowerOn` 이 false 인 Machine 에 wake-now 가 붙으면, 컨트롤러는 Warning Event(`UnknownProvider`, `CannotPowerOn`) 하나만 내고 상태를 바꾸지도 다시 보지도 않았다. 그 Machine 은 `Off`·wake-now 로 남아 `maxNodes` 자리를 쥐었다. `PowerOnSucceeded=False` 가 없어 scale-up 은 그것을 진행 중인 깨우기로 읽었고, 그 Machine 이 들어맞는 파드에는 어느 풀의 Machine 도 깨우지 않았다. 재시도 한도도 닿지 않아 사람이 wake-now 를 지울 때까지 그대로였다. CRD 가 provider 를 `wol` 로만 받아 지금은 닿지 않는 경로지만, Phase 2 에서 provider 가 늘면 살아난다.

- [x] **같은 실패 경로** — 등록 안 된 provider 와 `CanPowerOn=false` 를 power-on 에러로 돌려주는 판정 하나(`powerOn`)를 두고, `Off` 의 켜기와 Booting 중 재전송이 함께 쓴다. 그래서 다른 켜기 실패처럼 `PowerOnSucceeded=False`(reason `PowerOnFailed`), 15초 재시도, 한도 뒤 `Failed`(reason `PowerOnTimeout`)·wake-now 제거, 그 뒤 boot timeout 동안 자리 유지를 따른다. 이 경로는 `Off` 의 켜기 실패다. Booting 중 재전송의 실패는 로그와 메트릭만 남기고 boot timeout 을 따른다.
- [x] **곧바로 `Failed` 로 보내지 않음** — 등록은 다음 롤아웃에 바뀔 수 있다(롤백, 이미지보다 먼저 올라간 CRD). `Failed` 는 사람이 푸는 종료 상태라, 일시 어긋남을 영구 실패로 만들지 않도록 M5.17 의 한도를 그대로 쓴다.
- **동작 변화**: Warning Event reason `UnknownProvider`·`CannotPowerOn` 이 없어지고 `PowerOnFailed` 가 난다(메시지 `power-on failed: no power provider registered for "<이름>"` 또는 `power-on failed: provider "<이름>" cannot power on`). 첫 시도부터 `PowerOnSucceeded=False` 가 남고 `onp_power_on_total{result="error"}` 가 재시도마다 오른다. 그 Machine 이 들어맞는 파드는 같은 풀이나 다른 풀의 다른 Machine 이 곧바로 받는다. `maxNodes` 를 채운 풀에서는 `ScaleUpBlocked` 메시지에 그 Machine 이름이 나오고, 다른 Machine 이 깨워지기까지 한도 + boot timeout(기본 40분)이 걸린다. Booting 중에 provider 가 사라진 Machine 도 재전송마다 error 로 센다(전에는 세지 않았다).
- **하지 않은 것**: 이 경우는 켜기 명령을 한 번도 보내지 않아 `Failed` 뒤 boot timeout 창이 필요 없지만 그대로 둔다(자리를 더 오래 잡는 쪽으로만 틀린다). 레지스트리는 실행 중 바뀌지 않으므로 15초 재시도는 헛수고다. scale-up 이 provider 를 보고 후보를 거르는 것은 하지 않았다. 사람이 붙인 wake-now 는 그것으로 막지 못하고, 이 수정 뒤에는 scale-up 이 그런 Machine 을 한 번 골라도 다음 판단에서 다른 Machine 으로 넘어간다.
- **업그레이드**: M5.18 과 함께 0.8.4 에 들어간다. CRD·RBAC·컨트롤러 인자 무변.
- [ ] **검증** — 실클러스터: 지금 CRD 는 provider 를 `wol` 만 받아 이 상태를 만들 수 없다. Phase 2 에서 provider 가 늘면, 그 provider 를 등록하지 않은 컨트롤러로 깨워 `PowerOnFailed`, 한도 뒤 `Failed`, 다른 Machine 깨우기를 본다. 그 전까지는 단위 테스트(`unpowerable_provider_test.go`)가 근거다.

### M5.20 — 운영자가 보는 신호 두 가지 (차트 0.8.5)

**왜**: 0.8.3 실클러스터 전원 사이클(2026-12-13)에서 Machine 이 Ready 가 된 직후 `controller_runtime_reconcile_errors_total{controller="nodepool"}` 가 0 에서 1 로 올랐다. 로그는 `update status for nodepool "<풀>": ... the object has been modified`. 같은 날 0.8.4 사이클(깨우기와 끄기)에서는 오르지 않았다. 따로, M5.18 의 boot timeout 창 동안 막힌 파드의 `ScaleUpBlocked` 는 무엇이 자리를 잡았는지도 언제 풀리는지도 말하지 않았다.

- [x] **NodePool status 쓰기 충돌** — `NodePoolReconciler` 는 캐시의 풀을 보고 개수가 바뀌었다고 판단한 뒤 그 resourceVersion 으로 status 전체를 Update 했다. Machine 은 Ready 를 쓰고 곧바로 wake-now 를 지운다(0.8.4 사이클 watch 에서 풀의 개수 쓰기 8ms 뒤). 그 두 번째 쓰기가 돌린 reconcile 이 방금 쓴 개수가 캐시에 닿기 전에 돌면 Update 가 Conflict 로 실패한다. 타이밍에 달려 매번 나지는 않는다. 끌 때도 같은 모양이 있다. scale-down 이 cooldown 도장을 찍고 Machine 이 Ready 를 떠나면, 개수 쓰기가 그 도장보다 늦게 캐시를 읽을 수 있다(같은 watch 에서 도장 16ms 뒤 개수 쓰기). 이제 캐시가 개수 변화를 보이면 서버의 풀을 다시 읽어 확인하고, 서버에 이미 그 개수가 있으면 쓰지도 `Membership` Event 를 내지도 않는다. 쓸 때는 `totalMachines`·`readyMachines` 만 merge patch 로 보낸다. 개수는 Machine 만으로 정해지고 `lastScaleUpTime`·`lastScaleDownTime` 은 scale-up·scale-down 이 각자 patch 하므로, 잠금 없이도 서로 지우지 않는다.
- [x] **`ScaleUpBlocked` 메시지** — boot timeout 창 동안 자리를 잡은 `Failed` Machine(reason `BootTimeout`·`PowerOnTimeout`)의 이름과 자리가 풀리는 시각을 붙인다. 예: `pool "gpu" is at its maxNodes cap; not waking a node for this pod (Machine "slow" failed its wake and holds a slot until 2026-01-01T12:20:00Z in case its node still comes up)`. 상한 계산, 다시 판단할 시각, 메시지가 판정 하나(`failedWakeHolding`)를 쓴다. 그래서 메시지는 자리로 세지 않는 Machine 이나 지난 시각을 대지 않는다.
- [x] **Event 가 쌓이지 않는 형태** — 남은 시간 대신 풀리는 시각(RFC3339, UTC)을 쓰고 이름을 정렬해, 창 안에서 다시 판단해도 메시지가 같다. client-go 의 Event 상관기는 메시지가 같은 반복을 Event 하나의 count 로 묶는다. 메시지가 다르면 10분 안에 9개까지 따로 만들고, 그 뒤는 `(combined from similar events)` Event 하나에 묶는다. 1분 간격 10번 보내 보면 시각은 Event 객체 1개, 남은 시간은 10개였다. 객체 단위 Warning 예산(처음 25개, 그 뒤 5분에 1개)은 메시지와 상관없이 같다.
- **동작 변화**: 정상 흐름에서 `controller_runtime_reconcile_errors_total{controller="nodepool"}` 와 그 ERROR 로그가 오르지 않는다. 캐시가 개수 변화를 보일 때마다 NodePool GET 이 하나 는다(Machine 이 Ready 로 들고 날 때, 풀에 Machine 이 들고 날 때). `ScaleUpBlocked` 메시지가 길어지고, 켜기가 실패 중인 Machine 이름이 정렬된다.
- **하지 않은 것**: `Failed` 로 Node 가 켜진 채 자리를 잡은 Machine(`ShutdownTimeout`·`TemplateRejected`, 창이 지난 뒤 늦게 켜진 노드)은 메시지에 넣지 않았다. 풀리는 시각이 없고, Node 가 Ready 라 `kubectl get nodes` 로 보인다. Machine status 의 Update 들은 그대로 버전 잠금을 쓴다. 전이를 읽은 상태로 정하므로 잠금이 맞다.
- **업그레이드**: CRD·RBAC·컨트롤러 인자 무변. 이미지와 차트 버전만(Argo CD 면 `targetRevision`). 컨트롤러는 이미 nodepools `get` 권한이 있다.
- [x] **검증 (2026-12-21, 실클러스터, 0.8.5)** — 0.8.5 의 실기 전원 사이클 네 번(2026-12-13 한 번, 2026-12-21 세 번) 동안 `controller_runtime_reconcile_errors_total{controller="nodepool"}` 가 0 이었다. 컨트롤러는 각 날짜 안에서 재시작하지 않았다. 2026-12-13 의 사이클은 실시간 관찰이 중간에 끊겨, 사이클 뒤에 읽은 누적 메트릭으로 확인한 것이다. 2026-12-21 에 풀 멤버·Ready 개수가 10번 바뀌는 동안(M5.18 시험 6번, M5.17 시험 4번) `Membership` Event 가 10번 났다. 그중 여섯은 count 가 2 이상이었다(2 가 넷, 3 이 둘). 앞서 난 같은 메시지의 Event 와 recorder 가 묶은 것으로 추정한다(확인하지 않았다). `ScaleUpBlocked` 의 새 메시지(자리를 잡은 `Failed` Machine 이름과 풀리는 시각)는 M5.17 의 `PowerOnTimeout` 창과 M5.18 의 `BootTimeout` 창 양쪽에서 나왔다. 창 안에서 Event 가 하나로 묶이는 것은 M5.18 에서 Event 객체 하나에 count 10 으로 보았다.
- [ ] **검증 (남음)** — 충돌이 나던 타이밍을 일부러 만들지는 않았다. 오류 0 은 네 번의 사이클에서 충돌이 나지 않았다는 관찰이고, 수정이 충돌을 막았다는 직접 증거는 아니다.

### M5.21 — 깨울 때마다 나던 `CapacityDrift` (차트 0.8.6)

**왜**: 실클러스터에서 GPU Machine 을 깨울 때마다 Ready 순간 `CapacityDrift` 가 났다. 원인은 둘이다. device plugin 은 Node 가 Ready 가 된 뒤 30~90초에 `nvidia.com/gpu` 를 등록해, Ready 순간에는 0 이었다(실기 부팅 4번 모두, Prometheus 측정). 같은 기기·같은 커널에서도 allocatable memory 가 부팅마다 몇 Ki 씩 달랐다(16128660Ki, 16128668Ki, 16128672Ki). 매번 나는 경고는 진짜 불일치까지 무시하게 만든다.

- [x] **확장 자원은 drain 시작 때** — 선언한 확장 자원(fit 과 같은 `isExtendedResource`)은 Ready 때 비교하지 않고 `Ready → Draining`(`startDraining`) 때 비교한다. 자동 scale-down 은 Ready 뒤 2분(readySettle)과 `consolidateAfter` 가 지나야 drain 을 시작하므로 device plugin 이 등록할 시간이 있었다. 그때도 없거나 다르면 진짜 차이다. fit 은 선언한 확장 자원에 상한을 걸지 않아, 장치가 끝내 잡히지 않는 Machine 을 GPU 파드 때문에 계속 깨운다. 이 경고가 그것을 알리는 신호다.
- [x] **버린 자리** — Ready 순간에 0 이면 건너뛰기: Ready 순간에는 늘 0 이라 확장 자원 검사가 사실상 사라진다. Ready 뒤 일정 시간에 다시 비교: 그 시각에는 전이가 없어 "한 번" 을 기억할 status 필드가 필요하거나(CRD 변경), Node 가 바뀔 때마다 다시 낸다. `Off` 로 가며 Node 스냅숏을 찍을 때(`releaseNode`): `nodeRetention: Delete` 풀에만 있고, Node 가 이미 NotReady 라 꺼지는 중에 device plugin 이 kubelet 보다 먼저 멈췄으면 0 이 남을 수 있다.
- [x] **memory 는 1Mi 까지** — `allocatableNoise`. 실측 흔들림은 12Ki 다. 비율(예: 0.1%)은 큰 노드에서 수백 Mi 가 되어 kubelet 예약 변경 같은 실제 변화를 덮으므로 고정값을 골랐다. cpu 등 나머지 자원은 정확히 비교한다. 15Gi 선언에 약 15.38Gi 보고(2.5%), 4코어·8Gi 선언에 20코어·62Gi 보고는 그대로 경고한다.
- [x] **판정 분리** — `capacity_drift.go`: 비교할 자원을 고르는 판정(`isNativeResource`·`isExtendedResource`), 요약(`allocatableDrift`), 자원별 허용 차이(`sameAllocatable`). 메시지에 매번 바뀌는 값이 없어 반복은 Event 하나로 묶인다.
- **동작 변화**: Ready 때의 `CapacityDrift` 에 확장 자원이 빠지고, memory 1Mi 이하 차이가 빠진다. 선언한 확장 자원이 다르면 `Draining` Event 바로 뒤에 `CapacityDrift`(메시지 `declared spec.capacity differs from Node "<이름>" allocatable as it leaves service: nvidia.com/gpu declared 1, Node reports 0 (...)`)가 난다. 확장 자원을 선언한 Machine 은 drain 을 시작할 때 Node 를 캐시에서 한 번 더 읽는다. fit, 상태 전이는 바뀌지 않는다.
- **하지 않은 것**: drain 되지 않는 노드(계속 바쁜 노드, always-on)는 확장 자원을 비교하지 않는다. Ready 직후 device plugin 등록 전에 수동 drain-now 를 걸면 확장 자원 경고가 거짓으로 날 수 있다. 1Mi 보다 크게 흔들리는 기기는 아직 보지 못했다.
- **업그레이드**: CRD·RBAC·컨트롤러 인자 무변. 이미지와 차트 버전만(Argo CD 면 `targetRevision`).
- **수정 전 실기 관찰 (2026-12-21, 0.8.5)**: Ready 때 난 경고 원문은 `memory declared 15Gi, Node reports 16128672Ki; nvidia.com/gpu declared 1, Node reports 0`. Ready 때 Node 의 `nvidia.com/gpu` allocatable 은 0 이었다. 한 번은 Ready 순간에 0 이고 31초 뒤 1 이 됐다. 다른 한 번은 Ready 15초 뒤에 0, 2분 50초 뒤에 1 이었다(그 사이 언제 바뀌었는지는 재지 않았다). memory allocatable 은 두 번 모두 16128672Ki 였다. 이 수정의 전제(장치 플러그인은 Ready 뒤에 등록된다)를 실기에서 다시 확인한 것이다.
- [x] **검증** — 2026-12-23, 0.8.6, 선언 memory `15750Mi`, GPU 1. 깨우기 한 번에서 `CapacityDrift` 는 0건이었다. Ready 순간 Node 는 memory 16128668Ki, `nvidia.com/gpu` 0 을 보고했다(0.8.5 가 경고하던 조건이다). GPU 는 Ready 41초 뒤 1 이 됐고, 12분 뒤 자동 scale-down 이 drain 을 시작할 때도 1 이었다.
- [ ] **검증 (남음)** — 깨우기를 몇 번 더 해도 Ready 때 `CapacityDrift` 가 없는지(이번에는 한 번 봤다). device plugin 을 막은 채(예: 그 노드에서 DaemonSet 을 빼고) 깨운 뒤 drain 하면 `Draining` 뒤에 `nvidia.com/gpu declared 1, Node reports 0` 이 나는지.

### M5.22 — 반복 Event 에 밀려 버려지던 `PowerOnTimeout` (차트 0.8.6)

**왜**: 운영자는 `kubectl describe machine` 의 Event 만으로 흐름을 따라갈 수 있어야 한다. 그런데 켜기가 계속 실패하다 한도(30분)를 넘어 `Failed` 가 되는 순간의 `PowerOnTimeout` Warning 이 API 서버에 닿지 않았다. client-go recorder 의 spam filter 는 출처·객체·Event 종류마다 처음 25개, 그 뒤 5분에 1개만 보낸다(reason·메시지는 보지 않는다). 15초마다 나던 `PowerOnFailed` 가 약 6분에 Machine 의 Warning 예산을 다 썼고, 한도에서는 같은 reconcile 의 `PowerOnFailed` 직후에 `PowerOnTimeout` 이 나 토큰이 하나도 남지 않았다. 막힌 파드에 60초마다 나던 `ScaleUpBlocked` 도 약 31분에 예산을 다 써, 그 뒤 바뀐 메시지가 버려질 수 있었다. 기존 단위 테스트는 상관기가 없는 `FakeRecorder` 를 써서 보지 못했다.

- [x] **전수 조사** — 같은 객체에 reconcile 마다 다시 나는 Event 는 여덟이다. `PowerOnFailed`(15초), `NodeRetained`·`NodeDeleteFailed`(`Off` reconcile 마다, 깨우기 실패 중이면 15초), `DuplicateNode`(60초), `ScaleUpBlocked`(60초 또는 자리가 풀리는 시각), `ScaleDownBlocked`(30초), scale-down 보류의 `PoolConflict`(watch 마다), Node 템플릿 쓰기가 실패해 백오프로 재시도하는 동안의 `PoolConflict`·`ReservedLabel`. 나머지는 상태 전이 때 한 번 난다.
- [x] **5분 간격** — `repeated_events.go` 의 `repeatedEvents`. 같은 Event(객체 UID·이름, 종류, reason, 메시지)를 5분(`eventRepeatInterval`) 안에 다시 내지 않고, 그 밖의 Event 는 곧바로 낸다. 위 여덟만 이것을 거친다. 5분은 예산이 차는 주기라 이어지는 조건 하나가 쓰는 만큼 다시 찬다. 다시 낸 Event 는 API 서버에서 TTL 을 새로 센다. 상태 전이 Event 는 그대로 매번 난다.
- [x] **scale-down 보류** — `ScaleDownBlocked`·`PoolConflict` 는 보류가 시작·변경될 때 한 번만 났다(M5.12). Event 가 TTL 로 사라지면 보류가 보이지 않았다. 같은 규칙으로 옮겨 5분마다 다시 난다. 따로 두던 보류 기억(`holds`)은 지웠다.
- [x] **버린 자리** — 상관기 설정(spam key 에 reason·메시지): deprecated 인 manager `EventBroadcaster` 옵션이 필요하고, 메시지가 매번 바뀌는 Event 는 예산 없이 나간다. recorder 전체를 감싸기: 5분 안에 다시 일어난 전이(깨우기 → 끄기 → 깨우기)의 `Ready`·`Waking` 등이 사라진다. Event 마다 따로 판정: 같은 문제가 다음 반복 Event 에서 다시 생긴다. reason 마다 마지막 메시지만 기억하기: 두 메시지를 오가면 매번 "바뀜" 이라 예산을 다시 쓴다.
- [x] **재생 테스트** — `event_budget_test.go`. reconciler 를 가짜 시계 위에서 requeue 와 기본 rate limiter 대로 돌리고 모든 Event 를 기본 설정의 `record.EventCorrelator` 에 넣는다. 여덟 흐름에서 종료·변경 Event 가 원인이 생긴 그 re-check 에 닿고, 이어지는 조건의 Event 가 6분보다 오래 끊기지 않는지 본다. 0.8.5 코드에서는 여덟 흐름 모두 실패한다.
- **동작 변화**: 위 여덟 Event 는 처음과 메시지가 바뀔 때 곧바로, 같은 조건이 이어지면 5분마다 난다. Event 의 count 는 시도 횟수가 아니다(시도는 로그·`onp_power_on_total{result="error"}`·condition). 기본 한도에서 `PowerOnTimeout` 이, 한도 즈음 바뀐 `ScaleUpBlocked` 메시지가 닿는다. scale-down 보류는 이어지는 동안 5분마다 다시 나고, 보류가 풀렸다가 5분 안에 같은 메시지로 돌아오면 다시 나지 않는다(조금 전 Event 가 남아 있다). 반복을 막는 기억은 컨트롤러 메모리에만 있어 재시작 뒤 첫 반복은 곧바로 나간다. 상태 전이, fit, 켜기·끄기 명령의 시점은 바뀌지 않는다.
- **하지 않은 것**: shutdown-agent 의 `PowerOffFailed` 는 실패마다 백오프로 다시 나지만 출처가 달라 컨트롤러 예산을 쓰지 않고, shutdown timeout(5분) 안에 약 16번이라 자기 예산(25)도 넘지 않는다. `Adopted` 는 Node 템플릿 쓰기가 실패하면 백오프 재시도마다 다시 나지만 전이 Event 라 두었다. `InvalidSelector` 는 NodePool 이 바뀔 때와 재동기(10시간)마다라 두었다. `maxNodes` 에 닿은 풀이 둘 이상이면 `ScaleUpBlocked` 메시지가 캐시 목록 순서에 따라 마지막 풀의 것이 되어, 메시지가 re-check 마다 오갈 수 있다(코드로 추론, 관찰하지 않았다). 반복 기억이 메시지째 세므로 예산은 메시지 수만큼만 쓴다. 한 Machine 에 같은 종류(Warning·Normal)의 반복 조건이 둘 이상 함께 이어지면 5분마다 들어오는 것보다 많이 써서 예산이 준다. 둘이면 약 2시간 뒤 바닥난다. 둘이 함께 이어지는 경우는 켜기 실패 중의 `NodeRetained`·`NodeDeleteFailed` 이고, 켜기 실패는 기본 한도(30분)에서 끝나 재생 테스트에서 종료 Event 가 닿았다. 한도를 2시간보다 길게 잡고 Node 도 남기는 경우는 확인하지 않았다.
- **업그레이드**: CRD·RBAC·컨트롤러 인자 무변. M5.21 과 함께 0.8.6 에 들어간다.
- **수정 전 실기 관찰 (2026-12-21, 0.8.5)**: M5.17 의 "관찰되지 않은 것" 이 수정 전 동작의 실기 증거다. 기본 한도(30분)에서 `PowerOnTimeout` Event 가 API 서버에 나타나지 않았고 `PowerOnFailed` 는 122번 가운데 30번만 닿았다.
- [x] **검증** — 2026-12-23, 0.8.6. M5.17 과 같은 방법(agent 가 400 으로 거절하는 시험 Machine, maxNodes=1, 기본 한도 30분)으로 다시 돌렸다. 켜기는 122번 실패했고 `PowerOnFailed` 는 처음과 5분마다 모두 6번 났다. 한도에서 `Failed` 가 된 그 초에 `PowerOnTimeout` 이 한 번 났다(0.8.5 는 0번). 먼저 막힌 파드의 `ScaleUpBlocked` 는 같은 메시지로 처음과 5분마다 6번 났고, `Failed` 30초 뒤의 다음 re-check 에서 바뀐 메시지의 새 Event 가 났다. 자리는 `Failed` 10분 뒤에 풀려 같은 풀의 다른 Machine 이 깨어났다. reconcile 오류와 컨트롤러 재시작은 0 이었다.
- [ ] **검증 (남음)** — minNodes 에 막힌 빈 노드에서 `ScaleDownBlocked` 가 5분마다 다시 나는지 본다.

---

## v1.0 — 필수 범위

**기준**: 1.0 은 세 가지를 약속한다. 아래 항목은 모두 이 셋 가운데 하나를 지키는 데 필요하다.

1. 이미지를 직접 빌드하지 않고 설치할 수 있다.
2. 어떤 실패에서도 `Machine.status` 를 손으로 고치지 않고 벗어날 수 있다.
3. 1.0 에서 받아들인 객체와 설정이 1.x 안에서 깨지지 않는다.

셋째 때문에 순서가 있다. 검증을 조이거나 이름을 바꾸는 일은 1.0 뒤에는 호환성을 깨는 변경이라 앞에 둔다.

- [ ] **V1.1 CRD 검증** (기준 3) — 나중에 실패할 값을 `kubectl apply` 에서 거부한다: 형식이 틀린 기간, `wol` 블록이 없는 `provider: wol`, 음수 capacity, `minNodes > maxNodes` 등. CRD 스키마와 CEL 로 하고 webhook 은 두지 않는다. 풀 selector 겹침처럼 두 객체를 함께 봐야 하는 것은 지금처럼 Event 로 알린다.
- [ ] **V1.2 `Failed` 복구** (기준 2) — 지금은 `kubectl patch --subresource=status` 로만 벗어난다.
  - [ ] Node 의 실제 상태가 답을 주면 컨트롤러가 스스로 벗어난다. 늦게라도 Ready 가 된 노드는 `Ready` 로 편입하고, drain 이 제한 시간 안에 끝나지 않은 노드는 `Failed` 로 보내지 않고 `Ready` 로 돌린다.
  - [ ] 깨우다 실패한 Machine 은 `maxNodes` 자리를 놓은 뒤 scale-up 이 마지막 후보로 다시 깨운다. 건강한 후보가 있으면 고르지 않는다.
  - [ ] 끄기를 확인하지 못한 실패는 모호하므로 `Failed` 에 남긴다. 운영자는 어느 실패에서든 `onp.io/wake-now` 로 다시 시작한다.
  - [ ] 결함: 같은 Node 를 가리키는 Machine 둘이 `Off` 이면 scale-up 이 그중 하나를 고르고 깨우는 중으로 본다. 건강한 다른 Machine 이 있어도 파드가 계속 Pending 이다(시뮬레이션에서 12시간).
- [ ] **V1.3 API `v1`** (기준 3) — `onp.io/v1` 을 저장 버전으로 두고 `v1alpha1` 은 당분간 함께 제공한다. 그 전에 필드를 한 번 훑고, `Machine` 이름을 유지할지 정한다(Cluster API 와 이름이 겹친다. 1.0 뒤에는 바꿀 수 없다).
- [ ] **V1.4 공개 배포물** (기준 1) — 태그를 밀면 이미지 셋과 Helm 차트가 공개 레지스트리에 올라가고 릴리스 노트가 생긴다. 차트에 `imagePullSecrets` 를 더한다.
- [ ] **V1.5 호환성 약속** (기준 3) — 지원하는 Kubernetes 버전, 1.x 에서 지키는 것(CRD, values, 컨트롤러 인자, 메트릭, 어노테이션), 업그레이드 절차를 문서로 정한다.
- [ ] **V1.6 실기 확인과 RC** — 아직 보지 못한 경로 가운데 1.0 이 약속하는 것을 확인한다: 밖에서 끈 노드(`NodeLost`), 손으로 켠 노드(`Adopted`), wol-agent 다운과 토큰 불일치, V1.2 의 복구. 그다음 `1.0.0-rc.1` 을 배포해 두 주 동안 문제없이 도는지 본다.

**1.0 에 넣지 않는 것**: 아래 Phase 2, 3 의 나머지. 모두 필드나 enum 값을 더하는 일이라 1.x 에서 호환성을 깨지 않고 넣을 수 있다.

- IPMI, Redfish, hard-cut: 확인할 BMC 장비가 없다. 확인하지 못한 전원 제어를 1.0 의 약속에 넣지 않는다.
- 묶음 스케줄링, `WhenUnderutilized`: 최적화다. 지금은 노드를 하나씩 깨워 느릴 뿐, `maxNodes` 안에서 파드는 모두 받는다.
- 대시보드, dry-run: 있으면 편하지만 없어도 기준 셋을 지킨다.

---

## Phase 2 — 운영성

- [ ] 배치 스케줄링 + bin-packing (여러 pending 파드 → 최소 노드 집합)
- [ ] `WhenUnderutilized` consolidation (Karpenter 스타일)
- [ ] **IPMI provider** (full bidirectional: PowerOn / PowerOff / PowerStatus)
  - [ ] BMC provider 를 넣기 전에 Booting 중 `PowerOn` 재전송을 마지막 전송 시각 기준으로 제한한다. 지금은 reconcile 마다 보내 wake 한 번에 4~6번 나가고, 호출이 초 단위인 BMC 에서는 worker 하나가 막혀 다른 Machine 의 reconcile 이 늦어진다. 이미 켜진 시스템에 켜기 명령을 받으면 오류로 답하는 BMC 가 있을 수 있다(추정). 전송 시각을 `status` 에만 적으면 부족하다: 두 번째 reconcile 이 첫 번째 직후에 시작하면 캐시에 그 값이 아직 없다.
- [ ] Prometheus / Grafana 샘플 대시보드
- [ ] Dry-run 모드 (PowerOn/Off 호출 로깅만)
- [ ] `provider.PowerOff` 활성화 — 무응답 노드 hard-cut fallback

---

## Phase 3 — 확장

- [ ] **Redfish provider**
- [ ] **Script provider** (escape hatch — 사용자 정의 셸 스크립트)
- [ ] 노드 OS 업데이트 윈도우 (꺼진 노드를 주기적으로 깨워 패치 적용 후 재차단)
- [ ] Multi-cluster 지원 (선택)
- [ ] 다중 서브넷 wol-agent 라우팅 (`Machine.spec.power.wol.subnet`)

---

## 메모 / 결정 기록

- **매직 패킷**은 외부 라이브러리 없이 직접 구현 (102 bytes, 단순).
- **Drain** 은 client-go 의 Eviction API 직접 사용 (`kubectl/pkg/drain` 은 의존성이 큼).
- **Fit checker** 는 kube-scheduler framework 를 가져오지 않고 핵심 predicate 만 자체 구현 (Karpenter 와 같은 선택).
- **상태 머신 source of truth** 는 `Machine.status` (CRD-driven choreography). 컨트롤러 ↔ shutdown-agent 사이 직접 RPC 없음.
- **Phase 1 끄기 경로**는 항상 `shutdown-agent` — `provider.PowerOff` 는 Phase 2 의 hard-cut fallback 용으로 인터페이스에만 자리.
- **알려진 한계 — 노드 WoL (ONP Non-Goal)**: 검증 환경의 일부 NIC(Realtek RTL8125B)은 장시간 종료 후 WoL 매직 패킷에 응답하지 않는다. 정밀 진단(2026-06-15) 결과 노드 측 설정은 정상(WoL 무장 `g`, ASPM/EEE off, PCI·ACPI wakeup enabled, PME D3cold) — 원인은 장시간 S5 에서 이더넷 링크가 끊기는 것으로, **스위치 포트의 green-ethernet/EEE 가 1순위 의심**(이전 ErP 가설은 short-off 성공으로 폐기). ONP 송신/인증/boot-timeout 은 정상이며 불응답 시 `Failed` 로 안전 처리. 근본 해결은 스위치 EEE off 또는 독립 전원 경로(Intel NIC / Phase 2 IPMI provider).
- **e2e 자동화는 두지 않는다** (2026-12-23): kind 와 envtest 는 이 저장소에 무겁다. 전원 사이클 전체와 차트 권한은 외부를 모킹한 `TestPowerCycle` 이 보고, 실제 API 서버와 하드웨어는 배포 뒤 실기로 확인한다.
- **디자인 doc 권위 출처**: <https://www.industrialempathy.com/posts/design-docs-at-google/>
