# ADR-093: The Go code is one module

Date: 2026-12-29

## Status

Accepted by the owner, 2026-12-29. Supersedes [ADR-035](./ADR-035-go-module-dependency-declarations.md).

## Context

ADR-035 kept eight Go modules under one `go.work` and added a gate check that they declare the same versions. It said to
think again about one module when the cost of that check becomes too high.

The cost grew. One check became four scripts: declared versions, versions below the selected ones, each module without the
workspace, and the list of modules itself. They had about 500 lines, and the gate self-test had 180 more. The vulnerability
scan ran eight times. An update of one shared dependency changed up to eight manifests, and Dependabot could not always do
that in one pull request.

The benefit did not come. The components have one version and one release, and no other repository imports them.

## Possible Solutions

- **Option 1: one module, `shared/go` moves to `shared`.**
    - Pros:
        - Two versions of one dependency are not possible, so no check is necessary.
        - Import paths do not change.
    - Cons:
        - One large rename.
        - The module boundary no longer separates the services. Another rule must do that.
- **Option 2: one module, `shared/go` stays.**
    - Pros:
        - No directory moves.
    - Cons:
        - 124 files get a new import path, `ticketing/shared/go/...`.
- **Option 3: keep eight modules.**
    - Pros:
        - No change.
    - Cons:
        - The cost above stays.

## Decision

**We adopt Option 1.** The root `go.mod` declares the module `ticketing`. There is no `go.work`.

- **Versions.** `go.mod` is the one list of Go versions. `go mod tidy` maintains it.
- **Service boundaries.** A service does not import the code of another service. Two rules enforce this. Go refuses an import
  of an `internal/` package from outside its parent directory, and almost all service code is there. A `depguard` rule in
  `.golangci.yml` refuses the rest, and it also keeps `ticketing/shared` out of `smoke`, which tests the system from the
  outside. A new component needs its own entry in that rule.
- **Tool.** The `oapi-codegen` `tool` line of [ADR-009](./ADR-009-contract-first-apis.md) is now in the root `go.mod`.
- **Other trees.** `go.mod` ignores `docs`, `node_modules`, `test` and `web`, so `./...` means the Go components.
- **Records.** Older ADRs and learnings keep the path `shared/go`. Read it as `shared`.

## Consequences

- Positive: one lint, one test, one vet and one vulnerability scan cover all packages. The scan now also reads the tests with
  the `smoke` build tag in each service, which it did not do before.
- Positive: `make lint-go` and `make test-go` share their work between components.
- Negative: `go.mod` no longer shows which component needs a dependency. Use `go mod why -m <module>` or
  `go list -deps ./services/<name>/...`.
- Negative: a dependency that only one service uses is in the module graph of all of them. It is not in their binaries.
- Reversal condition: a component gets its own release, or another repository must import one.

## References

- Related ADRs: [ADR-001](./ADR-001-go-typescript-stack.md) and [ADR-002](./ADR-002-services-from-day-one.md) (one
  repository, one release), ADR-009, ADR-035
