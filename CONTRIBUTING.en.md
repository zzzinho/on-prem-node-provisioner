# Contributing

[한국어](CONTRIBUTING.md)

Thank you for your interest in ONP. This document explains how to build and test the code and how to open a PR. To learn what the project is and how it works, read [`README.en.md`](README.en.md) first.

## Before you start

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
- Helm 3 or later (for `helm lint`)
- Docker buildx (only if you build the images yourself)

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

## Security issues

Do not report a vulnerability in a public issue. Follow the process in [`SECURITY.en.md`](SECURITY.en.md).

## License

The code that you contribute is distributed under the same [Apache License 2.0](LICENSE) as the repository.
