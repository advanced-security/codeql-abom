# One definition of "verified", shared by developers and CI.

# Runtime output stays under one gitignored checkout directory; the corpus is not temporary.
ABOM_TMP  ?= $(CURDIR)/.abom

ABOM_ADDR ?= 127.0.0.1:8099
ABOM_DB   ?= $(ABOM_TMP)/db/abom.db
ABOM_LOG  ?= $(ABOM_TMP)/logs/serve.log
ABOM_PID  ?= $(ABOM_TMP)/serve.pid
ABOM_UI   ?= $(ABOM_TMP)/ui
ABOM_WORK ?= $(ABOM_TMP)/work
# The operator's query pack; without one no request can be authored and the catalog shows no progress.
ABOM_QL   ?= $(ABOM_TMP)/ql/custom
# Built CodeQL databases are kept here, so a run queries them again rather than extracting anew.
ABOM_DATABASES ?= $(ABOM_TMP)/databases
db-absolute = $(if $(filter postgres://% postgresql://%,$(1)),$(1),$(abspath $(1)))

# Extra server flags; `ABOM_SERVE_FLAGS=--expand` starts discovery.
ABOM_SERVE_FLAGS ?=

# Pin the Go toolchain so vet, test and lint read the same export data as CI.
GOTOOLCHAIN := go1.26.0
export GOTOOLCHAIN

# The linters' versions, which CI and the agent install from the same file.
include .github/actions/setup-verify-tools/versions

BIN      := bin/codeql-abom
# Repository Go source only: a killed go test leaves unformatted cgo output under $(ABOM_TMP).
GO_FILES := $(shell find . \( -path ./ui -o -path '$(patsubst $(CURDIR)/%,./%,$(abspath $(ABOM_TMP)))' \) -prune -o -name '*.go' -print)

# Empty is a development build. A release sets it, e.g. ABOM_VERSION=v2.27.1-next.1.
ABOM_VERSION ?=
CODEQL_VERSION := $(patsubst v%,%,$(shell cat .codeql-version))
LDFLAGS := -X main.codeqlVersion=$(CODEQL_VERSION) $(if $(ABOM_VERSION),-X main.version=$(patsubst v%,%,$(ABOM_VERSION)))
# What every platform's archive shares: the published interface, its notices and its SDK.
ABOM_RELEASE ?= $(ABOM_TMP)/release

.PHONY: backend-test bench build chart check check-corrupt corpus check-release-version check-versions clean demo demo-check demo-login \
	demo-reset download e2e e2e-corpus e2e-corpus-run e2e-run e2e-signin e2e-signin-run oidc-issuer go-test test-postgres test-sqlite \
	fmt itest js kind-up lint logs package pins publish ql \
	quality release-archive release-ui restart script-test security-test selfcheck serve shellcheck start status stop style \
	test ui ui-test verify vet workflows

.DEFAULT_GOAL := build

## verify: every check, as the groups scripts/verify.groups names run side by side, each logging under
## $(ABOM_TMP)/verify; what defines verified. ABOM_VERIFY_JOBS=1 runs one group at a time. CI runs the
## same targets as jobs.
verify:
	@ABOM_VERIFY_LOGS="$(ABOM_TMP)/verify" scripts/verify.sh $(shell sed -n '/^[a-z]/p' scripts/verify.groups)

## check: what the diff against main touched, chosen by scripts/check-changed.py and run as verify
## runs; between changes, never what calls work done.
check:
	@ABOM_TMP="$(ABOM_TMP)" python3 scripts/check-changed.py

## go-test: the Go tests of ABOM_GO_PACKAGES, without the race detector; `make check` names them.
go-test:
	@mkdir -p "$(ABOM_TMP)/gotest"
	@TMPDIR="$(ABOM_TMP)/gotest" go test -count=1 -timeout=20m $(ABOM_GO_PACKAGES)

## bench: time the store read paths against a real corpus.
ABOM_BENCH_DB ?= $(ABOM_TMP)/bench.db
bench:
	@if [ ! -f "$(ABOM_BENCH_DB)" ]; then \
		echo "bench: set ABOM_BENCH_DB to an isolated corpus snapshot"; \
	fi
	@ABOM_BENCH_DB="$(ABOM_BENCH_DB)" go test ./internal/... -run '^$$' -bench . -benchmem

build:
	@go build -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/codeql-abom

## download: fetch the pinned Go toolchain and every module, so a build reaches no network.
download:
	@go mod download

## check-corrupt: catch a duplicated package clause.
check-corrupt:
	@awk '/^package /{n[FILENAME]++} END{for (f in n) if (n[f] > 1) {print "CORRUPT: " f " has " n[f] " package clauses"; bad=1}; exit bad}' \
		$(GO_FILES) && echo "corruption: none"

clean:
	@rm -rf bin dist

## corpus: build a populated database from the recorded fixtures under testdata/corpus.
ABOM_CORPUS_DB ?= $(ABOM_TMP)/corpus/abom.db
# The query pack a server is given with --custom-ql-dir, replaced on every build like the database.
ABOM_CORPUS_QL ?= $(ABOM_TMP)/corpus/ql
corpus:
	@if [ "$(abspath $(ABOM_CORPUS_DB))" = "$(abspath $(ABOM_DB))" ]; then \
		echo "corpus: refusing to overwrite the configured working database."; exit 1; \
	fi
	@ABOM_DB="$(ABOM_CORPUS_DB)" go run ./cmd/abom-corpus --queries "$(ABOM_CORPUS_QL)"

## demo: serve a Demo over fictional repositories, creating it first; Ctrl-C stops it. See docs/demo.md.
ABOM_DEMO_DIR  ?= $(ABOM_TMP)/demo
ABOM_DEMO_ADDR ?= 127.0.0.1:8090
demo: build publish
	@ABOM_DEMO_DIR="$(abspath $(ABOM_DEMO_DIR))" ABOM_DEMO_ADDR="$(ABOM_DEMO_ADDR)" ABOM_UI="$(abspath $(ABOM_UI))" \
		scripts/demo.sh serve

## demo-check: list what a Demo needs and what is missing; demo-login: save its Copilot credential.
demo-check:
	@ABOM_DEMO_DIR="$(abspath $(ABOM_DEMO_DIR))" scripts/demo.sh check
demo-login:
	@ABOM_DEMO_DIR="$(abspath $(ABOM_DEMO_DIR))" scripts/demo.sh login

## demo-reset: start the Demo over with a new dataset, discarding what was practiced.
demo-reset: build
	@ABOM_DEMO_DIR="$(abspath $(ABOM_DEMO_DIR))" ABOM_DEMO_ADDR="$(ABOM_DEMO_ADDR)" scripts/demo.sh reset

## e2e: drive the published interface in a real browser.
ABOM_E2E_DIR   ?= $(ABOM_TMP)/e2e
ABOM_E2E_DB    ?= $(ABOM_E2E_DIR)/abom.db
ABOM_E2E_PORT  ?= 8231
ABOM_E2E_FLAGS ?=
# Playwright positional filters; empty runs every spec.
ABOM_E2E_SPECS ?=
# One page or tag: `/codeql?tab=runs`, `inventory:workflows`, `node`.
ABOM_E2E_PAGE ?=
# Browser channel; empty uses Playwright's pinned Chromium.
ABOM_E2E_CHANNEL ?=
# Query pack for --custom-ql-dir; empty serves none.
ABOM_E2E_QL ?=
## e2e-corpus: the same suite against the shared data set rather than an empty database.
e2e-corpus: corpus
	@ABOM_E2E_DB="$(call db-absolute,$(ABOM_CORPUS_DB))" ABOM_E2E_QL="$(abspath $(ABOM_CORPUS_QL))" $(MAKE) e2e

## e2e-run, e2e-corpus-run: run against existing binary, UI and database.
e2e-corpus-run:
	@case "$(ABOM_CORPUS_DB)" in postgres://*|postgresql://*) ;; *) \
	if [ ! -f "$(ABOM_CORPUS_DB)" ]; then \
		echo "e2e-corpus-run: no fixture database; 'make corpus' builds it."; \
		echo "e2e-corpus-run: the server would otherwise make an empty one, and every"; \
		echo "e2e-corpus-run: populated assertion would skip and be reported as a pass."; exit 1; \
	fi ;; esac
	@if [ ! -f "$(ABOM_CORPUS_QL)/qlpack.yml" ]; then \
		echo "e2e-corpus-run: no query pack at $(ABOM_CORPUS_QL); 'make corpus' lays it out."; exit 1; \
	fi
	@ABOM_E2E_DB="$(call db-absolute,$(ABOM_CORPUS_DB))" ABOM_E2E_QL="$(abspath $(ABOM_CORPUS_QL))" $(MAKE) e2e-run

## `e2e` builds, then runs; recursion keeps `make -j e2e` from starting too early.
e2e: build publish
	@$(MAKE) e2e-run

e2e-run:
	@if [ "$(abspath $(ABOM_E2E_DB))" = "$(abspath $(ABOM_DB))" ]; then \
		echo "e2e: refusing to run against the configured working database."; \
		echo "e2e: take a copy first, and note that cp does not read the WAL:"; \
		echo "  use a backend-native snapshot rather than the live store"; exit 1; \
	fi
	@if [ ! -d ui/tests/e2e/node_modules ]; then \
		echo "e2e: installing the harness into ui/tests/e2e"; \
		(cd ui/tests/e2e && npm ci --no-fund --no-audit) || exit 1; \
	fi
	@if [ "$(ABOM_E2E_DB)" = "$(ABOM_E2E_DIR)/abom.db" ]; then rm -rf "$(ABOM_E2E_DIR)"; fi
	@mkdir -p "$(ABOM_E2E_DIR)"
	@cd ui/tests/e2e && \
		ABOM_E2E_BIN="$(CURDIR)/$(BIN)" \
		ABOM_E2E_DB="$(ABOM_E2E_DB)" \
		ABOM_E2E_UI="$(ABOM_UI)/wwwroot" \
		ABOM_E2E_PORT="$(ABOM_E2E_PORT)" \
		ABOM_E2E_CHANNEL="$(ABOM_E2E_CHANNEL)" \
		ABOM_E2E_PAGE="$(ABOM_E2E_PAGE)" \
		ABOM_E2E_QL="$(ABOM_E2E_QL)" \
		npx playwright test $(ABOM_E2E_FLAGS) $(ABOM_E2E_SPECS)

## e2e-signin: the interface with sign-in on, signing people in through the test identity provider
## in infra/tests/oidc-issuer, which is built here and never shipped.
ABOM_E2E_SIGNIN_DIR ?= $(ABOM_TMP)/e2e-signin
ABOM_E2E_ISSUER    ?= $(ABOM_TMP)/oidc-issuer
e2e-signin: build publish oidc-issuer
	@$(MAKE) e2e-signin-run

oidc-issuer:
	@go build -o "$(ABOM_E2E_ISSUER)" ./infra/tests/oidc-issuer

e2e-signin-run:
	@rm -rf "$(ABOM_E2E_SIGNIN_DIR)" && mkdir -p "$(ABOM_E2E_SIGNIN_DIR)"
	@cd ui/tests/e2e && \
		ABOM_E2E_BIN="$(CURDIR)/$(BIN)" \
		ABOM_E2E_ISSUER_BIN="$(abspath $(ABOM_E2E_ISSUER))" \
		ABOM_E2E_SIGNIN_DB="$(ABOM_E2E_SIGNIN_DIR)/abom.db" \
		ABOM_E2E_UI="$(ABOM_UI)/wwwroot" \
		ABOM_E2E_CHANNEL="$(ABOM_E2E_CHANNEL)" \
		npx playwright test -c playwright.signin.config.mjs $(ABOM_E2E_FLAGS)

fmt:
	@out=$$(gofmt -l $(GO_FILES) 2>&1 || true); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi; \
	echo "gofmt: clean"

## kind-up: run ABOM on a local kind cluster with its PKI, PostgreSQL and object store; safe to rerun.
kind-up:
	@infra/tests/kind/up.sh

## js: test browser code that Go and Razor checks do not see.
js:
	@node --test ui/wwwroot/js/*.test.js ui/tests/e2e/*.test.mjs ui/tools/*.test.mjs && echo "js: ok"

## script-test: test development harness lifecycle without starting a database.
script-test:
	@python3 -m unittest discover -s scripts -p 'test_*.py'

## backend-test: the same as test-postgres, kept for the name people already use.
backend-test: test-postgres

# Part of `verify`; missing golangci-lint is reported directly.
lint:
	@if ! command -v golangci-lint >/dev/null 2>&1; then \
		echo "golangci-lint is not installed: brew install golangci-lint"; exit 1; \
	fi
	@golangci-lint run ./... && echo "lint: clean"

## logs: follow the running server. Discovery writes one line per cycle and one per failure.
logs:
	@if [ ! -f "$(ABOM_LOG)" ]; then echo "no log at $(ABOM_LOG); make start first"; exit 1; fi
	@tail -n 40 -f "$(ABOM_LOG)"

## package: a self-contained drop of the binary and the interface it serves.
package: build publish
	@rm -rf dist && mkdir -p dist
	@cp $(BIN) dist/
	@cp -R "$(ABOM_UI)/wwwroot" dist/ui
	@echo "package: dist/codeql-abom + dist/ui"

## release-ui: the interface every platform's archive shares, into $(ABOM_RELEASE).
# The notices move into place only whole, and ui-tools.json comes last: release-archive refuses a
# directory without it, so one this stopped part-way is never archived.
release-ui: publish
	@rm -rf "$(ABOM_RELEASE)" && mkdir -p "$(ABOM_RELEASE)"
	@cp -R "$(ABOM_UI)/wwwroot" "$(ABOM_RELEASE)/wwwroot"
	@{ python3 scripts/release/notices.py nuget && python3 scripts/release/notices.py web; } \
		>"$(ABOM_RELEASE)/ui-notices.partial"
	@mv "$(ABOM_RELEASE)/ui-notices.partial" "$(ABOM_RELEASE)/ui-notices.txt"
	@python3 scripts/release/notices.py nuget-cyclonedx >"$(ABOM_RELEASE)/ui.cdx.json"
	@printf '{"dotnet": "%s"}\n' "$$(dotnet --version)" >"$(ABOM_RELEASE)/ui-tools.json"
	@echo "release-ui: $(ABOM_RELEASE)"

## release-archive: this platform's archive under dist/, from what release-ui wrote.
release-archive:
	@if [ -z "$(ABOM_VERSION)" ]; then \
		echo "release-archive: set ABOM_VERSION, such as ABOM_VERSION=v$(CODEQL_VERSION)"; exit 1; \
	fi
	@if [ ! -f "$(ABOM_RELEASE)/ui-tools.json" ]; then \
		echo "release-archive: nothing at $(ABOM_RELEASE); run 'make release-ui' first"; exit 1; \
	fi
	@scripts/release/assemble.sh "$(ABOM_VERSION)" "$(ABOM_RELEASE)" dist

## chart: lint and render the Helm chart for each profile, and check its refusals still refuse.
chart:
	@scripts/check-chart.sh

## pins: verify `.github/workflows/actions.lock` without editing it.
pins:
	@if ! gh actions-lock --help >/dev/null 2>&1; then \
		echo "gh actions-lock is not installed: gh extension install github/gh-actions-lock"; exit 1; \
	fi
	@gh actions-lock --verify-local --no-fix --no-interactive

## workflows: actionlint, with shellcheck, over the workflows here and in the query repository template.
workflows:
	@ACTIONLINT_VERSION=$(ACTIONLINT_VERSION) scripts/check-workflows.sh

## shellcheck: the repository's own shell scripts, as actionlint checks the workflows' steps.
shellcheck:
	@if ! command -v shellcheck >/dev/null 2>&1; then \
		echo "shellcheck is not installed: brew install shellcheck, or apt-get install shellcheck"; exit 1; \
	fi
	@shellcheck -x scripts/*.sh scripts/release/*.sh .github/actions/*/*.sh infra/tests/kind/*.sh && echo "shellcheck: clean"

## publish: build the interface into $(ABOM_UI). Separate from `ui`, which only typechecks it.
publish:
	@rm -rf "$(ABOM_UI)"
	@dotnet publish ui/Abom.WebAssembly.csproj -c Release -o "$(ABOM_UI)" --nologo -v quiet
	@echo "publish: $(ABOM_UI)/wwwroot"

## ql: query tests. Build lockfile-bearing test databases before `codeql test run`.
ql:
	@codeql test run --threads=0 ql/actions/graph-extraction/test ql/actions/findings/test

restart: stop start

## itest: exercise CodeQL protocols that only a real server can answer.
# Sparse-filter coverage needs source outside .github/.
ABOM_ITEST_DB ?= $(ABOM_TMP)/itest-db
ABOM_ITEST_SPARSE_DB ?= $(ABOM_TMP)/itest-sparse-db
# Assert that --overlay-base stays blocked for actions databases.
ABOM_ITEST_OVERLAY_DB ?= $(ABOM_TMP)/itest-overlay-db
itest:
	@if ! command -v codeql >/dev/null 2>&1; then \
		echo "the CodeQL CLI is not installed, and every test here shells out to it"; exit 1; \
	fi
	@mkdir -p "$(ABOM_TMP)/gotest"
	@if [ ! -d "$(ABOM_ITEST_DB)" ]; then \
		codeql database create "$(ABOM_ITEST_DB)" --language=actions \
			--source-root=ql/actions/graph-extraction/test/AbomEdges; \
	fi
	@if [ ! -d "$(ABOM_ITEST_SPARSE_DB)" ]; then \
		codeql database create "$(ABOM_ITEST_SPARSE_DB)" --language=actions \
			--source-root=internal/expand/testdata/sparse; \
	fi
	@if [ ! -d "$(ABOM_ITEST_OVERLAY_DB)" ]; then \
		codeql database create "$(ABOM_ITEST_OVERLAY_DB)" --language=actions --overlay-base \
			--source-root=internal/expand/testdata/sparse; \
	fi
	@ABOM_ITEST_DB="$(ABOM_ITEST_DB)" ABOM_ITEST_SPARSE_DB="$(ABOM_ITEST_SPARSE_DB)" \
		ABOM_ITEST_OVERLAY_DB="$(ABOM_ITEST_OVERLAY_DB)" ABOM_ITEST_CODEQL=1 TMPDIR="$(ABOM_TMP)/gotest" \
		go test -p 1 ./internal/runner/ ./internal/pipeline/ ./internal/expand/ ./internal/querypack/ -count=1
	@echo "itest: ok"

## quality: analyze our own source with our own tool, in every language we write.
quality: selfcheck
	@go run ./cmd/codeql-abom selfcheck --language=go \
		--suite advanced-security/abom-go-quality-src:codeql-suites/abom-go-quality.qls
	@go run ./cmd/codeql-abom selfcheck --language=csharp --source-root=ui \
		--suite advanced-security/abom-csharp-quality-src:codeql-suites/abom-csharp-quality.qls
	@go run ./cmd/codeql-abom selfcheck --language=javascript \
		--suite advanced-security/abom-javascript-quality-src:codeql-suites/abom-javascript-quality.qls
	@go run ./cmd/codeql-abom selfcheck --language=python --source-root=scripts \
		--suite advanced-security/abom-python-quality-src:codeql-suites/abom-python-quality.qls

## security-test: enforce the HTTP, deployed-query and authoring-worker trust boundaries, and that
## every way to change ABOM is a signed decision, without external services.
security-test:
	@scripts/security-test.sh

## selfcheck: run security regressions and our own analysis over our own workflows.
selfcheck: security-test
	@go run ./cmd/codeql-abom selfcheck \
		--suite advanced-security/abom-actions-selfcheck-src:codeql-suites/abom-selfcheck.qls

## serve: run in the foreground, for watching it work. `make start` for the background.
serve: build publish
	@mkdir -p "$(ABOM_WORK)" "$(dir $(ABOM_DB))" "$(dir $(ABOM_LOG))"
	@ABOM_DB="$(ABOM_DB)" $(BIN) serve --addr "$(ABOM_ADDR)" \
		--ui-dir "$(ABOM_UI)/wwwroot" --work-dir "$(ABOM_WORK)" --custom-ql-dir "$(ABOM_QL)" \
		--database-cache-dir "$(ABOM_DATABASES)" $(ABOM_SERVE_FLAGS)

## start: serve in the background, rebuilding both halves first.
start: build publish
	@# One dev server per machine; match executable names so this shell is excluded.
	@running=$$(for pid in $$(pgrep -x $(notdir $(BIN)) 2>/dev/null); do \
		case "$$(ps -o args= -p $$pid 2>/dev/null)" in (*" serve"*) echo $$pid;; esac; \
	done | tr '\n' ' '); \
	if [ -n "$$running" ]; then \
		echo "start: a server is already running, and only one is allowed:"; \
		ps -o pid=,args= -p $$running; \
		echo "start: use 'make restart', or 'make stop' first"; exit 1; \
	fi
	@mkdir -p "$(ABOM_WORK)" "$(dir $(ABOM_DB))" "$(dir $(ABOM_LOG))"
	@ABOM_DB="$(ABOM_DB)" $(BIN) serve --addr "$(ABOM_ADDR)" \
		--ui-dir "$(ABOM_UI)/wwwroot" --work-dir "$(ABOM_WORK)" --custom-ql-dir "$(ABOM_QL)" \
		--database-cache-dir "$(ABOM_DATABASES)" $(ABOM_SERVE_FLAGS) \
		>> "$(ABOM_LOG)" 2>&1 & echo $$! > "$(ABOM_PID)"
	@for i in 1 2 3 4 5 6 7 8 9 10; do \
		if ! kill -0 "$$(cat $(ABOM_PID))" 2>/dev/null; then \
			echo "start: the server exited during startup; see $(ABOM_LOG)"; \
			tail -n 20 "$(ABOM_LOG)"; rm -f "$(ABOM_PID)"; exit 1; \
		fi; \
		if curl -fsS -o /dev/null "http://$(ABOM_ADDR)/healthz" 2>/dev/null; then \
			echo "start: http://$(ABOM_ADDR) (pid $$(cat $(ABOM_PID)), log $(ABOM_LOG))"; \
			exit 0; \
		fi; \
		sleep 1; \
	done; \
	echo "start: no answer from http://$(ABOM_ADDR) within 10s; see $(ABOM_LOG)"; \
	tail -n 20 "$(ABOM_LOG)"; exit 1

status:
	@# Report servers started by hand too; test suites depend on this answer.
	@running=$$(for pid in $$(pgrep -x $(notdir $(BIN)) 2>/dev/null); do \
		case "$$(ps -o args= -p $$pid 2>/dev/null)" in (*" serve"*) echo $$pid;; esac; \
	done | tr '\n' ' '); \
	if [ -z "$$running" ]; then echo "status: not running"; exit 0; fi; \
	ps -o pid=,args= -p $$running; \
	out=$$(curl -sS -w ' %{http_code}' "http://$(ABOM_ADDR)/api/discovery/status") || exit 1; \
	case "$$out" in \
		(*" 200") echo "$${out% 200}";; \
		(*" 401") echo "status: sign-in is on, so discovery's state is shown in the interface after you sign in";; \
		(*) echo "$$out"; exit 1;; \
	esac

## stop: stop every abom server on the machine, including one started by hand.
stop:
	@stopped=0; \
	for pid in $$(pgrep -x $(notdir $(BIN)) 2>/dev/null); do \
		case "$$(ps -o args= -p $$pid 2>/dev/null)" in \
			(*" serve"*) kill "$$pid" 2>/dev/null && echo "stop: stopped pid $$pid"; stopped=1;; \
		esac; \
	done; \
	rm -f "$(ABOM_PID)"; \
	if [ $$stopped -eq 0 ]; then echo "stop: not running"; exit 0; fi; \
	for i in 1 2 3 4 5; do \
		still=$$(for pid in $$(pgrep -x $(notdir $(BIN)) 2>/dev/null); do \
			case "$$(ps -o args= -p $$pid 2>/dev/null)" in (*" serve"*) echo $$pid;; esac; \
		done); \
		[ -z "$$still" ] && exit 0; \
		sleep 1; \
	done; \
	echo "stop: a server is still running after 5s"; exit 1

## style: enforce one visual vocabulary.
style:
	@node ui/tools/check-style.mjs

## check-versions: keep suite, manifest and lock pins aligned.
check-versions:
	@./scripts/check-versions.sh

## check-release-version: a pre-release suffix reaches ABOM's pack versions and nothing else.
check-release-version:
	@./scripts/check-release-version.sh

## test: every Go test, on both store backends; CI runs the two halves as separate jobs.
test: script-test test-sqlite test-postgres

## test-sqlite: every package with the race detector, the store on SQLite; needs no Docker.
## Under $(ABOM_TMP) because checkout tests need git.
test-sqlite:
	@if ! command -v git >/dev/null 2>&1; then \
		echo "git is not installed, and the checkout tests need it"; exit 1; \
	fi
	@mkdir -p "$(ABOM_TMP)/gotest"
	@TMPDIR="$(ABOM_TMP)/gotest" go test ./... -count=1 -race -timeout=20m

## test-postgres: the read pool, store and graph suites against a Docker PostgreSQL, each in
## ABOM_TEST_SHARDS concurrent processes (default: one per CPU, at most 4).
test-postgres:
	@mkdir -p "$(ABOM_TMP)/gotest"
	@TMPDIR="$(ABOM_TMP)/gotest" python3 scripts/with-postgres.py store

## ui: catch Razor syntax errors that Go checks cannot see.
ui:
	@dotnet build ui/Abom.WebAssembly.csproj -c Release --nologo -v quiet && echo "ui: ok"

## ui-test: component behavior; layout stays in browser tests.
ui-test:
	@# Quiet, except that a failure is named: under load the log is the only place to find which.
	@dotnet test ui/tests/Abom.WebAssembly.Tests/Abom.WebAssembly.Tests.csproj \
		--nologo -v quiet --logger "console;verbosity=minimal" && echo "ui-test: ok"

vet:
	@go vet ./... && echo "vet: ok"
