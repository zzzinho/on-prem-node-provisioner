# 05 — `drain.force` 강제 evict

> **`drain.force: true` 는 do-not-disrupt 면제를 해제해 보호 파드까지 Eviction API 로 내린다 — 단 PDB 는 여전히 존중한다.** 운영자의 명시적 opt-in 으로만 동작하며, 노드가 비워지면 정상 poweroff 로 이어진다.

## 기능

`NodePool.spec.drain.force` 가 true 면 `MachineReconciler` 의 수동 drain(`onp.zzzinho.github.io/drain-now=true`)이 `onp.zzzinho.github.io/do-not-disrupt` 파드와 컨트롤러가 없는 파드도 evict 대상에 포함한다. evict 는 항상 Eviction API 를 거치므로 PodDisruptionBudget 은 그대로 적용된다(직접 Pod delete 아님).

## 목적

"강제로 내려야 하는" 상황을 안전하게 표현한다 — 데이터 손실 위험이 있는 동작은 기본 off(`force=false`)이고, 운영자가 의도를 명시했을 때만 보호를 푼다. 그래도 PDB 라는 마지막 안전선은 유지한다.

## 예상 결과

- `force=true` + do-not-disrupt 파드 `guarded` → drain 시 guarded **evict 진행**(Eviction API).
- 노드 비워짐 → `Draining → ShuttingDown → Off`(poweroff).
- (PDB 가 0 disruption 을 강제하면 그 파드는 여전히 안 내려가고 타임아웃 — PDB 우선.)

## 재현 방법

1. worker-1 이 Ready 일 때 [03 의 1](03-do-not-disrupt-pod.md#재현-방법)과 같은 Deployment `guarded` 를 만든다. `nodeName` 이나 모든 taint 를 견디는 toleration(`operator: Exists`)은 쓰지 않는다. evict 된 자리에 만들어진 새 파드가 cordon 된 worker-1 로 돌아와 노드가 비지 않는다.

2. 풀에 `force=true` 설정:

   ```bash
   kubectl patch nodepool demo --type merge -p \
     '{"spec":{"drain":{"force":true,"timeoutSeconds":120}}}'
   ```

3. 수동 drain 트리거 후 evict → poweroff 관찰:

   ```bash
   kubectl annotate machine worker-1 onp.zzzinho.github.io/drain-now=true --overwrite
   kubectl get machine worker-1 -w          # Draining -> ShuttingDown -> Off
   kubectl get pod -l app=guarded -o wide -w   # worker-1 에서 사라지고 다른 노드에 새로 뜬다
   kubectl get events --field-selector involvedObject.name=worker-1 | grep -E 'Draining|PoweringOff'
   ```

4. 검증 후 원복. 새 `guarded` 파드가 다른 노드에 뜨지 못하고 Pending 이면 ONP 가 그 파드를 위해 worker-1 을 다시 깨울 수 있다. 정상 동작이다.

   ```bash
   kubectl patch nodepool demo --type merge -p '{"spec":{"drain":{"force":false}}}'
   kubectl delete deployment guarded
   ```

> 이 테스트는 **의도적으로** 보호 파드를 내린다. force 의 반대(보호 유지)는 03 에서 확인한다.
