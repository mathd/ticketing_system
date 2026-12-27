# Ticketing system

Event ticketing platform — five Go services behind a gateway, TypeScript/React frontends,
built spec-first with AI-assisted development. See `docs/product/` for the brief/PRD and
`docs/adr/` for the binding decisions.

## Quickstart

Use `make up` for a new stack, or to start the same build again. Every clone uses the same Compose
project, `ticketing`, so `make up` builds the current checkout on the data that this project kept,
also when another clone made that data. A start after a change of the checkout, or from another
clone, can thus be an upgrade or a rollback. **Do not use `make up` for an upgrade or a rollback of
Payments or Commerce with kept data.** Use the Payments runbook instead, and read both of its
deployment sections before you start:
[refused payment tokens](docs/runbooks/payments.md#deployment-and-rollback-with-refused-payment-tokens-tkt-661)
and [the charge window](docs/runbooks/payments.md#deployment-and-rollback-with-the-charge-window-tkt-703).

```bash
make up      # first run generates a local credential (.env), then compose up --build --wait
```

No working service credential, database password, HMAC key, or signing seed is checked in, so
`make up` generates the missing local values in a gitignored `.env`. `make up` includes the
diagnostic-port overlay needed for Grafana and direct local service access. Base `docker compose up`
publishes only the gateway.

Then:

- Storefront through the gateway: <http://localhost:8080/>
- Back office: <http://localhost:8080/admin/>
- Scanner shell: <http://localhost:8080/scanner/>
- Aggregated health: <http://localhost:8080/healthz/all>
- Grafana (traces/logs/metrics): <http://localhost:3000/>

## Local gate

```bash
make check                 # drift + contract checks, then lint + test + build + smoke — exactly what CI runs
```

`make smoke` boots an isolated copy of the stack under a path-derived Compose project and
deterministic shifted ports. It runs the integration suite in `smoke/`; its default cleanup scope
is separate from your dev stack.
`scripts/gate-selftest.sh` proves the gate fails on seeded lint/test/build errors.

Prerequisites and pinned versions: [development](docs/development.md#toolchain).
Run `make deps` before the gate on a clean clone. Use [the documentation map](docs/README.md)
to load only the files needed for your task. `make down` deletes local volumes; see
[stopping without data loss](docs/development.md#everyday-loop).

## Layout

| Path | What |
|---|---|
| `services/{catalog,inventory,commerce,payments,access}` | the five Go services (ADR-002) |
| `gateway/` | public entry point, explicit route table |
| `web/storefront` | Astro 7 SSR storefront with React components (ADR-006) |
| `web/backoffice` | Astro 7 SSR staff back office with role-gated sessions (ADR-042) |
| `web/scanner` | React/Vite gate scanner served under `/scanner/` |
| `shared/go/` | shared kernel: cross-cutting packages; see the package map in docs/architecture.md; additions require an ADR |
| `smoke/` | black-box integration suite through the gateway |
| `docs/` | PRD, ADRs, architecture, conventions |

See `docs/architecture.md` for the system diagram and service ownership,
`docs/development.md` for the day-to-day workflow.
