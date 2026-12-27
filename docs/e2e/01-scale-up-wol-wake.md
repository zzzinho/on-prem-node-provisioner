# 01 — 자동 scale-up / WoL wake

> **풀에 맞는 unschedulable 파드를 만들면 ONP 가 적합한 꺼진 Machine 을 골라 실제 Wake-on-LAN 매직 패킷을 쏘고, 노드가 부팅돼 Ready 가 되면 파드가 스케줄된다.** 관측: `Off→Booting→Ready`, `onp_power_on_total` 증가, `onp_scale_up_latency_seconds` 기록(~45초).

## 기능

`scaleup` 컨트롤러가 pending·unschedulable 파드의 spec 을 보고, 꺼진 Machine 중 fit 하는 것을 골라 `onp.zzzinho.github.io/wake-now` 를 달아 PowerOn 한다(WoL provider → wol-agent 가 L2 브로드캐스트). 이게 ONP 의 "workload-aware proactive" 차별점이다.

## 목적

사용률 reactive 가 아니라 **pending 파드 spec 기반**으로 어느 노드를 깨울지 결정함을, 그리고 WoL 경로가 실하드웨어에서 실제로 노드를 켬을 확인한다.

## 예상 결과

- `up-probe` 파드 Pending(Unschedulable) → ONP 가 worker-1 선정 → Machine `Off→Booting→Ready`.
- worker-1 실제 부팅(노드 `Rebooted`/`NodeReady` 이벤트), kube-scheduler 가 파드 바인딩.
- `onp_power_on_total{provider="wol",result="success"}` 증가. 한 번 깨우는 데 1 보다 많이 오른다. 부팅 중에는 15초 뒤부터 wake 를 다시 보내고 그것도 센다.
- `onp_scale_up_latency_seconds_count` +1, `_sum` 에 power-on→Node Ready 초(관측치 ~44–48s) 누적.

## 재현 방법

1. 초기 상태 확인 — worker-1 이 `Off` 여야 함(아니면 02 로 끄거나 `onp.zzzinho.github.io/drain-now=true` 로 끈다):

   ```bash
   kubectl get machine worker-1 -o jsonpath='{.status.state}{"\n"}'   # Off
   ```

2. 풀에 맞는, fit 가능한 unschedulable 파드 생성:

   ```bash
   kubectl run up-probe --image=nginx --restart=Never \
     --overrides='{"spec":{"nodeSelector":{"onp.zzzinho.github.io/pool":"demo"},
       "containers":[{"name":"up-probe","image":"nginx",
       "resources":{"requests":{"cpu":"100m","memory":"64Mi"}}}]}}'
   ```

3. wake 진행 관찰:

   ```bash
   kubectl get machine worker-1 -w          # Off -> Booting -> Ready
   kubectl get nodes worker-1 -w            # NotReady -> Ready
   ```

4. 파드 스케줄 + 메트릭 확인:

   ```bash
   kubectl get pod up-probe -o wide                       # NODE=worker-1, Running
   curl -s localhost:8080/metrics | grep -E \
     '^onp_power_on_total|^onp_scale_up_latency_seconds_(count|sum)'
   ```

5. 정리:

   ```bash
   kubectl delete pod up-probe
   ```

### 함정 — 부팅이 boot timeout 안에 끝나지 않음

Machine 이 `Failed` 가 된다. 늦게라도 Node 가 Ready 가 되면 스스로 `Ready` 로 돌아온다. 아니면 원인을 고친 뒤 `kubectl annotate machine worker-1 onp.zzzinho.github.io/wake-now=true` 로 다시 깨운다.

### 함정 — 깨웠는데 파드가 Pending

`kubectl describe pod up-probe` 의 `FailedScheduling` Event 를 본다. 풀 라벨은 노드가 Ready 가 될 때 ONP 가 붙이므로, fit 이 보지 않는 조건(파드 간 affinity, topology spread, host port, 볼륨 개수)이나 남아 있는 운영자의 cordon 이 원인일 수 있다. 노드가 2분 동안 비어 있었는데도 파드가 올라가지 않으면 ONP 는 한동안 그 파드를 위해 이 노드를 깨우지 않는다(`ScaleUpFutile` Event).
