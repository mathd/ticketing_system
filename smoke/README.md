# Integration tests

Run `make smoke` from the repository root. [scripts/smoke.sh](../scripts/smoke.sh)
builds on the Makefile's host artifacts and starts an isolated Compose project.
It supplies the test environment and tears the stack down. Plain `go test` skips
the `smoke` build tag.

| What needs proof? | Where to add it | Focused command from the root |
|---|---|---|
| Inventory SQL, locks or constraints | Tagged tests in [Inventory](../services/inventory/README.md) | `SMOKE_PARTS=services-inventory make smoke` |
| Other services' database behavior | Tagged tests in the owning [service](../services/) | `SMOKE_PARTS=services-rest make smoke` |
| Routing, service interaction or broker behavior | This module, e.g. [checkout](checkout_test.go), [contention](inventory_contention_test.go) or [NATS](nats_acl_test.go) | `SMOKE_PARTS=e2e make smoke` |
| Named slow tests | See `SMOKE_SLOW_TESTS` in the script before selecting a part | `SMOKE_PARTS=e2e-slow make smoke` |

The shell checks for the [money journal](../scripts/smoke-journal.sh),
[ticket lifecycle](../scripts/smoke-lifecycle.sh) and [seat pins](../scripts/smoke-reconcile-pins.sh)
run from the smoke driver. Check these scripts when a CLI or its output changes.

For a new HTTP operation, check [validation](contract_validation_test.go),
[happy-path drivers](happy_path_coverage_test.go) and [TestMain](coverage_test.go).
Catalog enforces [operation coverage](../services/catalog/internal/api/coverage_test.go)
in its unit suite. A nonempty `-run` skips both coverage checks.

Read [CI split and coverage limits](../docs/testing.md#parallel-parts-in-ci) before
interpreting one part. See [browser tests](../test/browser/README.md) for form actions,
cookies, redirects and JavaScript.
