# Contributing

[한국어](CONTRIBUTING.md)

Thank you for your interest in ONP. This document explains how to build and test the code and how to open a PR. To learn what the project is and how it works, read [`README.en.md`](README.en.md) first.

## Before you start

- **Report bugs in [Issues](https://github.com/zzzinho/on-prem-node-provisioner/issues).** Include the ONP and Kubernetes versions, the output of `kubectl describe machine <name>`, and the controller logs. Remove any host names and addresses that you do not want to publish. For a security vulnerability, do not open an issue. Follow [`SECURITY.en.md`](SECURITY.en.md) instead. Issues and PRs in English are welcome.
- **We do not plan to add more features.** Version 1.0 will ship with the current features, and after that we will fix the problems that come up in use. The "Future Work" section of the design document and Phases 2 and 3 in the roadmap are not commitments.
- **For a change in behavior, open an issue first** to discuss the intent. You can open a PR directly for typos, documentation fixes, and added tests.
- **The design principles** are in [`docs/DESIGN.en.md`](docs/DESIGN.en.md). It covers the goals and non-goals, the state machine, failure modes, and trade-offs. Follow these principles in particular:
  - Do not create a default that silently loses data. Drain force is an explicit opt-in, and an ambiguous result moves to `Failed`.
  - Remove Pods only through the Eviction API, which respects PDBs. Do not delete Pods directly.
  - Always respect `minNodes`, `maxConcurrent`, `onp.zzzinho.github.io/do-not-disrupt`, and `onp.zzzinho.github.io/always-on`.
  - Give each component only the minimum RBAC that its job needs.
  - The `NodePool` and `Machine` CRD schemas and the `PowerProvider` interface must not break when they are extended. Adding a provider or a policy must take no more than registering an implementation or adding an enum value.
- **What is planned** is in [`ROADMAP.md`](ROADMAP.md) (Korean). It also records the changes in each milestone and the tests on a real cluster.

## Development environment

- Go: the version in the `go` directive of [`go.mod`](go.mod)
- `make`, `bash`, and `jq` (`make test` runs `scripts/check-existing-objects.sh`)
- Helm 3 or later (for `helm lint`)
- Docker buildx (only if you build the images). To build for arm64 and amd64 together, you also need QEMU to run the other architecture. Docker Desktop includes it.

You do not install `controller-gen` separately, because the `tool` directive in `go.mod` pins it. `make manifests` and `make generate` run it with `go tool controller-gen`.

## Build and test

```bash
make build      # go build ./...
make vet        # go vet ./...
make test       # go test ./... + test/crdvalidation
make fmt        # gofmt -w .
```

The unit tests use controller-runtime's fake client, so they need no cluster and no envtest binaries. Before you open a PR, also run the tests with the race detector and lint the chart. CI runs the same checks.

```bash
gofmt -l ./api ./cmd ./internal   # must print nothing
go test -race ./...
helm lint charts/onp
./scripts/check-event-reasons.sh   # the Event list in docs/operations matches the code
```

CI also runs `govulncheck` and checks that the three images build for linux/amd64 and linux/arm64, without pushing them. To run the same check as CI on your machine, set `PLATFORM`. The default is only `linux/amd64`.

```bash
make docker-check PLATFORM=linux/amd64,linux/arm64
```

## Generated files

If you change an API type (`api/v1alpha1/*_types.go`) or an RBAC marker (`// +kubebuilder:rbac:`), regenerate the files and include them in the same commit.

```bash
make generate   # zz_generated.deepcopy.go
make manifests  # config/crd/bases, charts/onp/crds, config/rbac/role.yaml
```

`make manifests` copies the CRDs in `config/crd/bases` to `charts/onp/crds` and keeps the two paths identical. Field comments become the `description` in the CRD, so write them as explanations for users. CI runs `make manifests` and then uses `git status --porcelain` to check whether the generated files differ from the commit.

If you change the controller's RBAC, keep the rules in `config/rbac/role.yaml` and in the chart's `charts/onp/templates/clusterrole.yaml` the same. (You copy the rules to the chart by hand.)

## Commits

- **DCO sign-off is required.** Every commit must have a `Signed-off-by` line, and a DCO check runs on every PR. `git commit -s` adds the line for you. Your sign-off means that you agree to the [Developer Certificate of Origin](https://developercertificate.org/).
- **Start the commit subject with a prefix.** Follow the convention of the existing history.
  - `feat:` new feature
  - `fix:` bug fix
  - `docs:` documentation
  - `chore:` build, cleanup, and other work
  - To name a scope, use parentheses. For example: `fix(scale-down): ...`, `fix(rbac): ...`
- Put one change in each commit. Separate unrelated cleanup from a change in behavior.

## PR process

1. Fork the repository and create a branch from `main`. Name the branch after the commit prefix, such as `fix/...`, `feat/...`, `docs/...`, or `chore/...`.
2. Add or update tests with your change. For a bug fix, a test that fails without the fix is helpful.
3. Pass the build, test, and generated-file checks above on your machine.
4. Open a PR against `main`. In the description, explain what you changed and why, how the behavior changes, what to watch for when upgrading (including any CRD or RBAC change), and how you tested it.
5. When CI and the DCO check pass and the review is finished, a maintainer merges the PR.

If you change a document, update both the Korean and the English version. If one of the languages is difficult for you, say so in the PR.

For tests that need real hardware (WoL wake, power-off), see the scenarios in [`docs/e2e/`](docs/e2e/README.md) (Korean). You can open a PR without testing on real hardware. State in the description what the unit tests cover.

## Releases

A maintainer follows these steps.

1. Open a PR that raises the version, and merge it into `main`. Change the following places.
   - `version` and `appVersion` in `charts/onp/Chart.yaml`. The two values must be the same.
   - `--version` in the install command of `README.md` and `README.en.md`, and the tested scope in "Project status"
   - Add release notes in `docs/releases/<version>.md`. State briefly, in English and Korean, what changed and what to do before an upgrade. They appear above the PR list in the GitHub Release.
2. Create the tag `v<version>` on the merged commit and push it.

   ```bash
   git switch main && git pull
   git tag v1.2.3
   git push origin v1.2.3
   ```

3. [`release.yml`](.github/workflows/release.yml) checks the tag and runs CI. Then it pushes the three images to `ghcr.io/zzzinho/<name>:<version>` and the chart to `oci://ghcr.io/zzzinho/charts/onp`, and it creates a GitHub Release. If the tag differs from the chart version, or the tagged commit is not on `main`, the workflow fails and publishes nothing.

If a release fails partway, re-run the failed jobs on the Actions page. The workflow skips images and charts that are already published and never overwrites them. If you must change the code, do not move the tag. Release a new version.

**After you publish a package under a new name for the first time**, check that you can pull it without logging in. The four current packages (`onp-controller`, `onp-wol-agent`, `onp-shutdown-agent`, and `charts/onp`) were public from the first release. If the new package is private, open its Package settings, select Change visibility, and select Public. You cannot make a public package private again ([GitHub documentation](https://docs.github.com/en/packages/learn-github-packages/configuring-a-packages-access-control-and-visibility)).

## Security issues

Do not report a vulnerability in a public issue. Follow the process in [`SECURITY.en.md`](SECURITY.en.md).

## License

The code that you contribute is distributed under the same [Apache License 2.0](LICENSE) as the repository.
