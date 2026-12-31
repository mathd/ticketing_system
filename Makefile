# Local gate (US-001) — `make check` runs all CI gate parts.
# ADR-095: serialize generation, then use Make dependencies for independent work.

BIN := $(CURDIR)/bin
# pinned so local and CI runs use the same linter (latest at time of pinning).
# v2.15.0 is built with go1.27 — check-go-toolchain asserts that against the
# active Go, so this pin and the CI go-version move together, never apart.
# That check compares the minor version only. A Go patch release can still
# break the linter: v2.13.2 cannot read the go1.27.2 export data (TKT-523).
# After a Go patch bump, run lint-go, not only check-go-toolchain.
GOLANGCI_VERSION := v2.15.0
# Named after the pin: a version bump names a path that does not exist yet, so
# make installs it instead of reusing the binary already sitting in ./bin.
GOLANGCI := $(BIN)/golangci-lint-$(GOLANGCI_VERSION)

# The smoke stack runs isolated (own compose project + shifted ports);
# lifecycle and env live in scripts/smoke.sh.

.PHONY: env-bootstrap check lint test build smoke smoke-hermetic browser onsale-load-full lint-go lint-ts test-go test-ts build-go build-ts build-gate-linux generate check-generate check-workflows check-scan-allowlist check-adr-numbers check-markdown-links check-hooks check-go-toolchain check-astro-image-premise check-all check-build check-parallel gate-services gate-e2e gate-e2e-slow test-go-static check-ci-static check-smoke-part gate-lock-held check-required-env up down clean

# `make check` IS the wrapper. It holds .gate.lock so nothing edits the tree
# mid-run (TKT-240), captures the log, and writes .gate.verdict from the exit
# code AND the log body — a chained, piped or backgrounded gate otherwise reports
# someone else's status (TKT-71/87/94/101/235). The stages live in check-all,
# which refuses to start without the lock, so there is no spelling of the gate —
# `sh -c`, `eval`, `nohup`, a newline — that runs unlocked.
check:
	@./scripts/gate.sh

# The outer -j1 holds the lock and finishes generation before any reader.
# Three isolated smoke projects leave two jobs for static checks and tests.
check-all: gate-lock-held deps check-generate
	$(MAKE) -j4 check-build
	$(MAKE) -j5 check-parallel

check-build: gate-lock-held build-gate-linux build-ts build-go check-workflows check-adr-numbers check-markdown-links check-go-toolchain
check-parallel: gate-lock-held gate-services gate-e2e gate-e2e-slow test-go-static check-scan-allowlist check-hooks check-required-env lint check-astro-image-premise test-ts

# Check the lock inside each job. Waiting on a shared prerequisite lets Make
# fill all five slots with static checks before any stack can start.
gate-services gate-e2e gate-e2e-slow:
	@$(require_gate_lock)
	./scripts/smoke.sh $(@:gate-%=%)

# CI runs the gate as parallel jobs (ADR-086). Each job runs one part through the
# same wrapper and lock. `static` is check-all itself with SMOKE_PARTS=none, so it
# cannot drift from the local gate; each smoke part is one part of scripts/smoke.sh.
# A passing part writes PART-PASS, which the merge guard does not accept. Locally,
# run `make check`.
check-ci-static:
	@./scripts/gate.sh --part static

check-ci-smoke-%:
	@./scripts/gate.sh --part smoke-$*

# Internal, like check-all: gate.sh sets SMOKE_PARTS to the one part.
check-smoke-part: gate-lock-held deps smoke

# The lock must be THIS run's, not merely present: a hand-made or stale lock is
# not evidence that a wrapper is holding the tree still. GATE_LOCK is a variable
# so the guard self-test can exercise it without touching the real lock.
GATE_LOCK ?= .gate.lock

define require_gate_lock
[ -n "$$GATE_TOKEN" ] && [ -e "$(GATE_LOCK)" ] \
	&& [ "$$(cut -d' ' -f1 < "$(GATE_LOCK)")" = "$$GATE_TOKEN" ] \
	|| { echo "check-all is internal: run 'make check' (or scripts/gate.sh), which takes the lock first." >&2; exit 2; }
endef

gate-lock-held:
	@$(require_gate_lock)

## ---- deps (self-contained gate: clean clone needs nothing pre-installed) ----
deps:
	pnpm install --frozen-lockfile

## ---- generate (contract-first, ADR-009: spec is the source of truth) ----
generate:
	./scripts/generate-api.sh

# The gate fails when committed generated code drifts from the spec.
GENERATED_API_OUTPUTS := $(shell ./scripts/generate-api.sh outputs)
check-generate: generate
	@./scripts/generate-api.sh verify-tracked
	@git diff --exit-code HEAD -- $(GENERATED_API_OUTPUTS) \
		|| { echo "generated code drifted from the OpenAPI spec — commit the output of 'make generate'" >&2; exit 1; }

## ---- GitHub workflows ----
# Keeps the required `check` context, the hermetic build and the security scans
# from being skipped or green without their work (TKT-324, ADR-081, ADR-086).
check-workflows:
	@node --test scripts/check-workflows.test.mjs
	@node scripts/check-workflows.mjs

## ---- vulnerability scan allowlist (TKT-335, ADR-081) ----
# Only the checks of the committed files, whose verdict does not depend on the
# clock: the schema, the dates, the 30-day cap, the pnpm mirror, the allowed
# pnpm settings and the refused suppression files. The clock checks (expiry,
# approval date in the future) run in the security workflow, inside
# `scan-allowlist.mjs audit`, before pnpm audits; not in this gate. A lapsed
# entry must not make every unrelated PR red (ADR-081).
check-scan-allowlist:
	@node --test scripts/scan-allowlist.test.mjs
	@node scripts/scan-allowlist.mjs check

## ---- Astro image premise (TKT-504, CVE-2026-93748) ----
# http-cache-semantics has no fixed release. The accepted risk in
# docs/conventions/security.md depends on one premise: the web apps do not use
# Astro image optimization. This guard fails when that premise stops being true.
# It imports each app's astro.config.mjs, so it runs after deps.
check-astro-image-premise:
	@node --test scripts/check-astro-image-premise.test.mjs
	@node scripts/check-astro-image-premise.mjs

## ---- ADR registry (an ADR number is a reference target) ----
# Two ADRs both numbered 055 made every bare `ADR-055` citation in code,
# migrations, OpenAPI and AGENTS.md ambiguous, and nothing in the gate noticed.
check-adr-numbers:
	@./scripts/check-adr-numbers.sh

## ---- agent guards (.claude/hooks) ----
# The PreToolUse guards refuse a merge that cannot contain the work, an
# attributed commit, and anything but waiting and reading while the gate holds
# the lock. A guard that fails open is silent, so the seeded-violation test runs
# in the gate like everything else. The hook cases work in a throwaway repo, so
# holding .gate.lock here does not skew them.
check-hooks:
	@./.claude/hooks/selftest.sh

## ---- Go toolchain agreement (local vs the pinned linter) ----
# A linter built with an older Go minor cannot type-check against a newer Go
# stdlib: it panics mid-lint, which reads as a code defect. Cheap, so it runs
# before the expensive stages rather than after them.
check-go-toolchain: $(GOLANGCI)
	@./scripts/check-go-toolchain.sh --selftest
	@./scripts/check-go-toolchain.sh $(GOLANGCI)

## ---- documentation cross-references ----
# ADR-062 pointed at a filename ADR-010 never had, so an inherited locking
# decision was unreachable and nothing noticed. Local and network-free: external
# URLs are never fetched.
check-markdown-links:
	@./scripts/check-markdown-links.sh

## ---- stack credential bootstrap (TKT-227) ----
# It bootstraps into a sandbox and costs about 7 seconds. `make check` never starts the
# `make up` stack, so without this target a variable that nothing generates stays green.
# The gate-selftest job has its mutation seeds, but the required check does not wait for that job.
check-required-env:
	@./scripts/check-required-env.sh

## ---- lint ----
lint: lint-go lint-ts

$(GOLANGCI):
	./scripts/install-golangci-lint.sh $(GOLANGCI_VERSION) $(BIN) $(notdir $(GOLANGCI))

lint-go: $(GOLANGCI)
	$(GOLANGCI) run --build-tags smoke ./...

lint-ts:
	pnpm -r lint

## ---- test ----
test: test-go test-ts

# The full gate also runs the mixed packages with their databases (ADR-094).
test-go-static:
	node --test scripts/go-test-packages.test.mjs
	@packages=$$(node scripts/go-test-packages.mjs static) && go test -count=1 $$packages

# -count=1 disables Go's test cache, deliberately (TKT-210).
#
# shared/cachetier's spec audit reads services/*/api/openapi.yaml. When it did so
# from a module of its own, Go's test caching did not track those files, so after a spec change it kept replaying a stale PASS: the audit was green locally
# through four gate runs and only failed in CI, which has no warm cache. A gate
# that can report a pass for code it did not run is not a gate, and this repo has
# been bitten by a falsely-green gate signal twice before (TKT-94, TKT-101).
#
# The cost is seconds on unit tests the gate already spends minutes beside.
# The tests with the build tag `smoke` run in the smoke stage, not here.
test-go:
	go test -count=1 ./...

test-ts:
	pnpm -r test

## ---- build ----
build: build-go build-ts

build-go:
	go build -o $(BIN)/native/ ./...
	go vet -tags smoke ./...

build-ts:
	pnpm -r build

# Static linux binaries for the smoke packaging images (compose.smoke.yaml).
# Separate from build-go: smoke images run distroless/static, so these must
# be CGO-free and linux-targeted regardless of the host.
GO_GATE_PKGS := $(foreach service,catalog inventory commerce payments access,ticketing/services/$(service)/cmd/$(service)) ticketing/gateway/cmd/gateway

build-gate-linux:
	@mkdir -p $(BIN)/gate
	CGO_ENABLED=0 GOOS=linux go build -trimpath -o $(BIN)/gate/ $(GO_GATE_PKGS)

## ---- smoke (integration seam; owns the stack lifecycle) ----
# Per-PR smoke runs against host-built artifacts (fast). The hermetic
# in-Docker build path is covered by `smoke-hermetic` (scheduled CI +
# triggered on PRs touching the build files) — see docs/testing.md.
smoke: build-gate-linux build-ts
	./scripts/smoke.sh

# The hermetic run skips the two services-* parts (ADR-086): those tests run
# `go test` on the host against PostgreSQL and never use an image built in
# Docker, so they would repeat what `make check` already ran on the same commit.
smoke-hermetic:
	SMOKE_HERMETIC=1 SMOKE_PARTS="e2e e2e-slow" ./scripts/smoke.sh

## ---- browser-submit gate (AGENTS.md) ----
# Deliberately NOT part of `make check`: it drives the host's real Chrome, so CI
# cannot run it and a developer without one must still be able to pass the gate.
# Run it for any ticket that adds or changes a storefront/back-office write form.
# Smoke submits selected forms with a Go client, but that client chooses the target,
# headers, cookies, and redirects itself. It cannot prove the rendered action,
# browser-generated Origin/Referer and SameSite behavior, JavaScript, or CSP.
# See scripts/browser.sh (TKT-228; review R6, 2026-08-19).
browser: build-gate-linux build-ts
	./scripts/browser.sh

# Full festival-NFR load profile (TKT-82) — on-demand, not part of `make check`.
# Runs the whole smoke suite with the on-sale profile switched to full and
# writes the machine-readable evidence to docs/evidence/TKT-82/.
onsale-load-full: build-gate-linux build-ts
	ONSALE_PROFILE=full \
	ONSALE_REPORT=$(CURDIR)/docs/evidence/TKT-82/full-profile.json \
	SMOKE_TEST_TIMEOUT=40m \
	./scripts/smoke.sh

## ---- dev conveniences ----
# One-time local credential bootstrap: no secret ships in this repo with a
# working default (TKT-83, extended to the three signing keys by ai-review S5).
# The logic moved to a script when it grew Ed25519 pairs — see
# scripts/env-bootstrap.sh for what is generated and why each value gets its own
# draw.
env-bootstrap:
	@./scripts/env-bootstrap.sh

# The direct-ports overlay is a DEV convenience (ai-review S11): compose.yaml
# publishes only the gateway, and local work wants psql, Grafana and the staff
# surfaces on loopback. A deployment starting from compose.yaml gets neither.
up: env-bootstrap
	docker compose -f compose.yaml -f compose.direct-ports.yaml up -d --build --wait

down:
	docker compose -f compose.yaml -f compose.direct-ports.yaml down -v

clean: down
	rm -rf bin web/scanner/dist web/storefront/dist web/backoffice/dist
