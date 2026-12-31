# 기여 안내

[English](CONTRIBUTING.en.md)

ONP 에 대한 관심에 감사. 이 문서는 코드를 빌드·테스트하고 PR 을 올리는 방법을 정리한 것. 프로젝트가 무엇이고 어떻게 동작하는지는 [`README.md`](README.md) 를 먼저 읽을 것.

## 시작하기 전에

- **버그는 [이슈](https://github.com/zzzinho/on-prem-node-provisioner/issues)로** 알릴 것. ONP 와 Kubernetes 버전, `kubectl describe machine <이름>` 의 출력, 컨트롤러 로그를 함께 적을 것. 공개하고 싶지 않은 호스트 이름과 주소는 가릴 것. 보안 취약점은 이슈 대신 [`SECURITY.md`](SECURITY.md) 의 방법으로 알릴 것.
- **새 기능은 더 늘리지 않을 계획.** 1.0 은 지금 있는 기능으로 내고, 그 뒤에는 쓰면서 드러난 문제를 고침. 설계 문서의 "Future Work" 절과 ROADMAP 의 Phase 2·3 은 약속한 일정이 아님.
- **동작을 바꾸는 변경은 먼저 이슈로** 의도를 공유할 것. 오타·문서 수정·테스트 추가는 바로 PR 을 올려도 됨.
- **설계 원칙**은 [`docs/DESIGN.md`](docs/DESIGN.md) 에 있음. 목표와 Non-Goals, 상태 머신, 실패 모드, 트레이드오프가 그 내용. 특히 다음은 지킬 것.
  - 조용히 데이터를 잃는 기본값 금지. drain force 는 명시적 opt-in 이고, 결과가 모호하면 `Failed` 로 전이.
  - 파드는 Eviction API 로만 내보냄(PDB 존중). 파드 직접 delete 금지.
  - `minNodes`, `maxConcurrent`, `onp.zzzinho.github.io/do-not-disrupt`, `onp.zzzinho.github.io/always-on` 을 항상 존중.
  - 각 컴포넌트의 RBAC 는 자기 일에 필요한 최소치만 부여.
  - `NodePool`·`Machine` CRD 스키마와 `PowerProvider` 인터페이스는 확장해도 깨지지 않아야 함. 새 provider·정책은 구현체 등록이나 enum 값 추가로 끝나야 함.
- **무엇이 계획돼 있는지**는 [`ROADMAP.md`](ROADMAP.md) 에 있음. 마일스톤별 변경과 실클러스터 검증 기록도 여기에 남김.

## 개발 환경

- Go: [`go.mod`](go.mod) 의 `go` 지시어 버전
- `make`, `bash`, `jq` (`make test` 가 `scripts/check-existing-objects.sh` 를 실행함)
- Helm 3 이상 (`helm lint` 용)
- Docker buildx (이미지를 빌드할 때만). arm64 와 amd64 를 함께 빌드하려면 다른 아키텍처를 실행할 QEMU 도 필요. Docker Desktop 에는 포함돼 있음.

`controller-gen` 은 `go.mod` 의 `tool` 지시어로 고정돼 있어 따로 설치할 필요 없음. `make manifests`·`make generate` 가 `go tool controller-gen` 으로 실행함.

## 빌드와 테스트

```bash
make build      # go build ./...
make vet        # go vet ./...
make test       # go test ./... + test/crdvalidation
make fmt        # gofmt -w .
```

단위 테스트는 controller-runtime 의 fake client 로 돌기 때문에 클러스터나 envtest 바이너리가 필요 없음. PR 을 올리기 전에 race detector 를 켠 테스트와 차트 lint 도 실행할 것. CI 도 같은 검사를 함.

```bash
gofmt -l ./api ./cmd ./internal   # 출력이 없어야 함
go test -race ./...
helm lint charts/onp
./scripts/check-event-reasons.sh   # 운영 안내의 Event 목록이 코드와 같은지
```

CI 는 이 밖에 `govulncheck` 를 돌리고, 이미지 셋이 linux/amd64 와 linux/arm64 로 빌드되는지 확인함(이미지를 올리지는 않음). 로컬에서 CI 와 같게 확인하려면 `PLATFORM` 지정. 기본값은 `linux/amd64` 하나.

```bash
make docker-check PLATFORM=linux/amd64,linux/arm64
```

## 생성물

API 타입(`api/v1alpha1/*_types.go`)이나 RBAC 마커(`// +kubebuilder:rbac:`)를 바꿨다면 생성물을 다시 만들어 같은 커밋에 포함.

```bash
make generate   # zz_generated.deepcopy.go
make manifests  # config/crd/bases, charts/onp/crds, config/rbac/role.yaml
```

`make manifests` 는 `config/crd/bases` 의 CRD 를 `charts/onp/crds` 로 복사해 두 경로를 똑같이 유지함. 필드 주석은 CRD 의 `description` 이 되므로 사용자가 읽을 설명으로 작성. CI 는 `make manifests` 를 돌린 뒤 `git status --porcelain` 으로 생성물이 커밋과 다른지 검사함.

컨트롤러 RBAC 를 바꿨다면 `config/rbac/role.yaml` 과 차트의 `charts/onp/templates/clusterrole.yaml` 규칙을 함께 맞출 것(차트 쪽은 손으로 옮김).

## 커밋

- **DCO 서명 필요.** 모든 커밋에 `Signed-off-by` 줄이 있어야 하고, PR 에 DCO 검사가 걸려 있음. `git commit -s` 로 커밋하면 자동으로 붙음. 서명은 [Developer Certificate of Origin](https://developercertificate.org/) 에 동의한다는 뜻.
- **커밋 제목은 접두어로 시작.** 기존 히스토리의 관례를 따름.
  - `feat:` 새 기능
  - `fix:` 버그 수정
  - `docs:` 문서
  - `chore:` 빌드·정리·기타
  - 범위를 밝히려면 괄호 사용. 예: `fix(scale-down): ...`, `fix(rbac): ...`
- 하나의 커밋에는 하나의 변경만. 동작 변경과 무관한 정리는 커밋을 분리.

## PR 흐름

1. 저장소를 fork 하고 `main` 에서 브랜치 생성. 브랜치 이름은 `fix/...`, `feat/...`, `docs/...`, `chore/...` 처럼 커밋 접두어를 따름.
2. 변경과 함께 테스트를 추가하거나 수정. 버그 수정이라면 수정 전에 실패하는 테스트가 있으면 좋음.
3. 위의 빌드·테스트·생성물 검사를 로컬에서 통과시키기.
4. `main` 을 대상으로 PR 열기. 본문에는 무엇을 왜 바꿨는지, 동작 변화와 업그레이드 시 주의점(CRD·RBAC 변경 여부), 어떻게 검증했는지를 기재.
5. CI 와 DCO 검사가 통과하고 리뷰가 끝나면 메인테이너가 머지함.

문서를 고치면 한국어판과 영어판을 함께 고칠 것. 한쪽 언어가 어려우면 PR 에 기재.

실하드웨어가 필요한 검증(WoL wake, 전원 차단)은 [`docs/e2e/`](docs/e2e/README.md) 의 시나리오 참고. 실하드웨어 검증이 없어도 PR 을 올릴 수 있음. 단위 테스트로 확인한 범위를 본문에 기재.

## 릴리스

메인테이너가 하는 절차.

1. 새 버전으로 올리는 PR 을 만들어 `main` 에 머지. 고칠 곳은 다음과 같음.
   - `charts/onp/Chart.yaml` 의 `version` 과 `appVersion`. 두 값은 같아야 함.
   - `README.md` 와 `README.en.md` 의 설치 명령에 있는 `--version`, "프로젝트 상태" 의 확인 범위
   - `docs/releases/<버전>.md` 에 릴리스 노트 추가. 바뀐 것과 업그레이드 전에 할 일을 영어와 한국어로 짧게 적음. GitHub Release 의 PR 목록 위에 붙음.
2. 머지된 커밋에 `v<버전>` 태그를 만들어 push.

   ```bash
   git switch main && git pull
   git tag v1.2.3
   git push origin v1.2.3
   ```

3. [`release.yml`](.github/workflows/release.yml) 이 태그를 확인하고 CI 를 돌린 뒤, 이미지 셋을 `ghcr.io/zzzinho/<이름>:<버전>` 에, 차트를 `oci://ghcr.io/zzzinho/charts/onp` 에 올리고 GitHub Release 를 만듦. 태그가 차트 버전과 다르거나 태그 커밋이 `main` 에 없으면 아무것도 올리지 않고 실패함.

중간에 실패하면 Actions 화면에서 실패한 job 을 다시 실행. 이미 올라간 이미지와 차트는 건너뛰고 덮어쓰지 않음. 코드를 고쳐야 한다면 태그를 옮기지 말고 새 버전을 낼 것.

**새 이름의 패키지를 처음 올린 뒤**에는 로그인하지 않은 상태로 받을 수 있는지 확인할 것. 지금의 네 패키지(`onp-controller`, `onp-wol-agent`, `onp-shutdown-agent`, `charts/onp`)는 첫 릴리스 때부터 공개 상태였음. 비공개로 올라갔다면 그 패키지의 Package settings 에서 Change visibility 로 Public 선택. 공개로 바꾼 패키지는 다시 비공개로 돌릴 수 없음([GitHub 문서](https://docs.github.com/en/packages/learn-github-packages/configuring-a-packages-access-control-and-visibility)).

## 보안 문제

취약점은 공개 이슈로 올리지 말고 [`SECURITY.md`](SECURITY.md) 의 절차를 따를 것.

## 라이선스

기여한 코드는 저장소와 같은 [Apache License 2.0](LICENSE) 으로 배포됨.
