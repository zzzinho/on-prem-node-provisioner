# 기여 안내

[English](CONTRIBUTING.en.md)

ONP 에 관심을 가져 주셔서 고맙습니다. 이 문서는 코드를 빌드·테스트하고 PR 을 올리는 방법을 정리합니다. 프로젝트가 무엇이고 어떻게 동작하는지는 [`README.md`](README.md) 를 먼저 읽어 주세요.

## 시작하기 전에

- **동작을 바꾸는 변경은 먼저 이슈로** 의도를 나눠 주세요. 오타·문서 수정·테스트 추가는 바로 PR 을 올려도 됩니다.
- **설계 원칙**은 [`docs/DESIGN.md`](docs/DESIGN.md) 에 있습니다. 목표와 Non-Goals, 상태 머신, 실패 모드, 트레이드오프를 다룹니다. 특히 다음은 지켜 주세요.
  - 조용히 데이터를 잃는 기본값을 만들지 않습니다. drain force 는 명시적 opt-in 이고, 결과가 모호하면 `Failed` 로 옮깁니다.
  - 파드는 Eviction API 로만 내보냅니다(PDB 존중). 파드를 직접 delete 하지 않습니다.
  - `minNodes`, `maxConcurrent`, `onp.zzzinho.github.io/do-not-disrupt`, `onp.zzzinho.github.io/always-on` 을 항상 존중합니다.
  - 각 컴포넌트의 RBAC 는 자기 일에 필요한 최소치만 둡니다.
  - `NodePool`·`Machine` CRD 스키마와 `PowerProvider` 인터페이스는 확장해도 깨지지 않아야 합니다. 새 provider·정책은 구현체 등록이나 enum 값 추가로 끝나야 합니다.
- **무엇이 계획돼 있는지**는 [`ROADMAP.md`](ROADMAP.md) 에 있습니다. 마일스톤별 변경과 실클러스터 검증 기록도 여기에 남깁니다.

## 개발 환경

- Go: [`go.mod`](go.mod) 의 `go` 지시어 버전
- `make`, `bash`, `jq` (`make test` 가 `scripts/check-existing-objects.sh` 를 실행합니다)
- Helm 3 이상 (`helm lint` 용)
- Docker buildx (이미지를 빌드할 때만). arm64 와 amd64 를 함께 빌드하려면 다른 아키텍처를 실행할 QEMU 도 필요합니다. Docker Desktop 에는 들어 있습니다.

`controller-gen` 은 `go.mod` 의 `tool` 지시어로 고정돼 있어 따로 설치하지 않습니다. `make manifests`·`make generate` 가 `go tool controller-gen` 으로 실행합니다.

## 빌드와 테스트

```bash
make build      # go build ./...
make vet        # go vet ./...
make test       # go test ./... + test/crdvalidation
make fmt        # gofmt -w .
```

단위 테스트는 controller-runtime 의 fake client 로 돌기 때문에 클러스터나 envtest 바이너리가 필요 없습니다. PR 을 올리기 전에 race detector 를 켠 테스트와 차트 lint 도 돌려 주세요. CI 가 같은 검사를 합니다.

```bash
gofmt -l ./api ./cmd ./internal   # 출력이 없어야 합니다
go test -race ./...
helm lint charts/onp
./scripts/check-event-reasons.sh   # README 의 Event 목록이 코드와 같은지
```

CI 는 이 밖에 `govulncheck` 를 돌리고, 이미지 셋이 linux/amd64 와 linux/arm64 로 빌드되는지 확인합니다(올리지 않습니다). 로컬에서 CI 와 같게 확인하려면 `PLATFORM` 을 줍니다. 기본값은 `linux/amd64` 하나입니다.

```bash
make docker-check PLATFORM=linux/amd64,linux/arm64
```

## 생성물

API 타입(`api/v1alpha1/*_types.go`)이나 RBAC 마커(`// +kubebuilder:rbac:`)를 바꿨다면 생성물을 다시 만들어 같은 커밋에 넣습니다.

```bash
make generate   # zz_generated.deepcopy.go
make manifests  # config/crd/bases, charts/onp/crds, config/rbac/role.yaml
```

`make manifests` 는 `config/crd/bases` 의 CRD 를 `charts/onp/crds` 로 복사해 두 경로를 똑같이 유지합니다. 필드 주석은 CRD 의 `description` 이 되므로 사용자가 읽을 설명으로 씁니다. CI 는 `make manifests` 를 돌린 뒤 `git status --porcelain` 으로 생성물이 커밋과 다른지 검사합니다.

컨트롤러 RBAC 를 바꿨다면 `config/rbac/role.yaml` 과 차트의 `charts/onp/templates/clusterrole.yaml` 규칙을 함께 맞춥니다(차트 쪽은 손으로 옮깁니다).

## 커밋

- **DCO 서명이 필요합니다.** 모든 커밋에 `Signed-off-by` 줄이 있어야 하고, PR 에 DCO 검사가 걸려 있습니다. `git commit -s` 로 커밋하면 자동으로 붙습니다. 서명은 [Developer Certificate of Origin](https://developercertificate.org/) 에 동의한다는 뜻입니다.
- **커밋 제목은 접두어로 시작합니다.** 기존 히스토리의 관례를 따릅니다.
  - `feat:` 새 기능
  - `fix:` 버그 수정
  - `docs:` 문서
  - `chore:` 빌드·정리·기타
  - 범위를 밝히려면 괄호를 씁니다. 예: `fix(scale-down): ...`, `fix(rbac): ...`
- 하나의 커밋은 하나의 변경을 담습니다. 동작 변경과 무관한 정리는 커밋을 나눕니다.

## PR 흐름

1. 저장소를 fork 하고 `main` 에서 브랜치를 만듭니다. 브랜치 이름은 `fix/...`, `feat/...`, `docs/...`, `chore/...` 처럼 커밋 접두어를 따릅니다.
2. 변경과 함께 테스트를 추가하거나 고칩니다. 버그 수정이라면 수정 전에 실패하는 테스트가 있으면 좋습니다.
3. 위의 빌드·테스트·생성물 검사를 로컬에서 통과시킵니다.
4. `main` 을 대상으로 PR 을 엽니다. 본문에는 무엇을 왜 바꿨는지, 동작 변화와 업그레이드 시 주의점(CRD·RBAC 변경 여부), 어떻게 검증했는지를 적습니다.
5. CI 와 DCO 검사가 통과하고 리뷰가 끝나면 메인테이너가 머지합니다.

문서를 고치면 한국어판과 영어판을 함께 고칩니다. 한쪽 언어가 어려우면 PR 에 적어 주세요.

실하드웨어가 필요한 검증(WoL wake, 전원 차단)은 [`docs/e2e/`](docs/e2e/README.md) 의 시나리오를 참고하세요. 실하드웨어 검증이 없어도 PR 을 올릴 수 있습니다. 단위 테스트로 확인한 범위를 본문에 적어 주세요.

## 릴리스

메인테이너가 하는 절차입니다.

1. 새 버전으로 올리는 PR 을 만들어 `main` 에 머지합니다. 고칠 곳은 다음과 같습니다.
   - `charts/onp/Chart.yaml` 의 `version` 과 `appVersion`. 두 값은 같아야 합니다.
   - `README.md` 와 `README.en.md` 의 설치 명령에 있는 `--version`, "프로젝트 상태" 의 확인 범위
2. 머지된 커밋에 `v<버전>` 태그를 만들어 push 합니다.

   ```bash
   git switch main && git pull
   git tag v1.2.3
   git push origin v1.2.3
   ```

3. [`release.yml`](.github/workflows/release.yml) 이 태그를 확인하고 CI 를 돌린 뒤, 이미지 셋을 `ghcr.io/zzzinho/<이름>:<버전>` 에, 차트를 `oci://ghcr.io/zzzinho/charts/onp` 에 올리고 GitHub Release 를 만듭니다. 태그가 차트 버전과 다르거나 태그 커밋이 `main` 에 없으면 아무것도 올리지 않고 실패합니다.

중간에 실패하면 Actions 화면에서 실패한 job 을 다시 실행합니다. 이미 올라간 이미지와 차트는 건너뛰고 덮어쓰지 않습니다. 코드를 고쳐야 한다면 태그를 옮기지 말고 새 버전을 냅니다.

**패키지를 처음 올린 뒤**에는 공개로 바꿔야 합니다. GHCR 패키지는 처음에 비공개라서 다른 사람이 받을 수 없습니다. `onp-controller`, `onp-wol-agent`, `onp-shutdown-agent`, `charts/onp` 네 패키지의 Package settings 에서 Change visibility 로 Public 을 고릅니다. 공개로 바꾼 패키지는 다시 비공개로 돌릴 수 없습니다([GitHub 문서](https://docs.github.com/en/packages/learn-github-packages/configuring-a-packages-access-control-and-visibility)).

## 보안 문제

취약점은 공개 이슈로 올리지 말고 [`SECURITY.md`](SECURITY.md) 의 절차를 따라 주세요.

## 라이선스

기여한 코드는 저장소와 같은 [Apache License 2.0](LICENSE) 으로 배포됩니다.
