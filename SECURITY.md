# 보안 정책

[English](SECURITY.en.md)

## 지원 버전

보안 수정은 최신 릴리스(가장 높은 `v*` 태그)와 `main` 브랜치에만 반영합니다. 이전 버전에 대한 백포트는 하지 않습니다. 최신 버전으로 올려 주세요.

API 는 `v1alpha1` 이고 아직 안정 버전이 아닙니다.

## 취약점 신고

취약점은 **공개 이슈나 PR 로 올리지 마세요.** GitHub 의 private vulnerability reporting 으로 알려 주세요.

1. 저장소의 **Security** 탭을 엽니다.
2. **Report a vulnerability** 를 누릅니다.
3. 영향받는 버전·컴포넌트, 재현 절차, 예상되는 영향을 적습니다.

신고 내용은 메인테이너만 볼 수 있고, 이후 논의도 그 신고(보안 권고 초안) 안에서 이어집니다. 수정이 나오면 같은 권고를 공개합니다. 응답 시한은 약속하지 않습니다.

## 보안상 민감한 부분

ONP 는 물리 노드의 전원을 다루므로, 아래 컴포넌트는 침해되면 영향이 큽니다. 설계 배경은 [`docs/DESIGN.md`](docs/DESIGN.md) 에 있습니다.

### onp-shutdown-agent (privileged DaemonSet)

- `privileged: true` 와 `hostPID: true` 로 실행되고, `nsenter` 로 호스트 PID 1 의 네임스페이스에 들어가 `systemctl poweroff` 를 실행합니다. 이 파드를 장악하면 그 노드의 호스트를 장악한 것과 같습니다.
- `onp.zzzinho.github.io/managed=true` 라벨이 붙은, ONP 가 끄는 노드에만 배치됩니다. 항상 켜진 노드에는 뜨지 않아야 합니다.
- Kubernetes API 권한은 Machine `get`/`list`/`watch` 와 Event `create`/`patch` 뿐입니다. Machine 상태를 쓰지 않으며, 자기 노드의 Machine 이 `ShuttingDown` 이 될 때만 전원을 끕니다.
- 설치 네임스페이스는 Pod Security Admission `privileged` 를 허용해야 합니다. 이 네임스페이스에 다른 워크로드를 두지 마세요.

### onp-wol-agent (hostNetwork DaemonSet)과 Bearer 토큰

- Wake-on-LAN 매직 패킷은 L2 브로드캐스트라 `hostNetwork: true` 로 실행됩니다. 그래서 NetworkPolicy 로 `/wake` 엔드포인트를 막을 수 없습니다.
- `/wake` 는 컨트롤러와 공유하는 Bearer 토큰으로 보호됩니다(`wolAgent.auth.enabled`, 기본 켜짐). 토큰을 끄면 클러스터 안의 어떤 파드나 이 포트에 닿는 어떤 호스트든 임의의 MAC 을 깨울 수 있습니다. 끄지 마세요.
- 토큰이 막지 못하는 것이 있습니다. Wake-on-LAN 자체에는 인증이 없어, 같은 L2 세그먼트의 호스트는 wol-agent 를 거치지 않고 직접 매직 패킷을 보낼 수 있습니다. 또 `/wake` 는 평문 HTTP 라, 컨트롤러와 agent 사이의 트래픽을 볼 수 있는 주체는 토큰을 읽을 수 있습니다.
- 차트가 Secret 을 관리하면 설치 때 무작위 토큰을 만들고 업그레이드 때 재사용합니다. `helm template`·Argo CD 처럼 클러스터를 조회할 수 없는 렌더러는 렌더할 때마다 새 토큰을 만들므로 `wolAgent.auth.existingSecret` 으로 직접 만든 Secret 을 지정하세요.
- 토큰을 담은 Secret 을 읽을 수 있는 주체는 노드를 깨울 수 있습니다. 설치 네임스페이스의 Secret 읽기 권한을 좁게 유지하세요.
- wol-agent 는 Kubernetes API 권한이 없습니다. ServiceAccount 에 바인딩된 Role 이 없고 토큰도 마운트하지 않습니다(`automountServiceAccountToken: false`).

### onp-controller RBAC

- 컨트롤러는 클러스터 범위 권한으로 Node 를 `patch`(cordon·라벨·taint)·`delete`(`nodeRetention: Delete`)하고, `pods/eviction` 으로 파드를 내보냅니다. 파드를 직접 delete 하지 않으며 PDB 를 존중합니다.
- 전체 규칙은 [`config/rbac/role.yaml`](config/rbac/role.yaml) 과 차트의 [`clusterrole.yaml`](charts/onp/templates/clusterrole.yaml) 에 있습니다. 컨트롤러 ServiceAccount 를 장악하면 노드를 비우고 끌 수 있으므로, 다른 워크로드와 ServiceAccount 를 공유하지 마세요.
- 파드를 만들 수 있는 사용자는 스케줄되지 못하는 파드로 노드를 켤 수 있습니다. `maxNodes` 로 상한을 두세요(기본은 무제한).
- `NodePool`·`Machine` 쓰기 권한은 곧 노드 전원 제어 권한입니다. 이 CRD 에 대한 RBAC 를 운영자에게만 주세요.
