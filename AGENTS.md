# baseveo-functions

The service that runs edge functions. How it works and how to configure it in `README.md`; the contract is `functions.md`: a change of behavior changes it in the same pull request.

## Commands

- `make check`: lint, unit tests with the race detector, build
- `make test-integration`: on a disposable Postgres (`BASEVEO_FUNCTIONS_TEST_DATABASE_URL`, as a superuser)
- `tests/check.py`, `tests/check-refusal.sh`: the image in real sandboxes, see `README.md`
- CI (`.github/workflows/check.yml`, on every push to `main` and every pull request): all of these, the sandboxes on amd64 and arm64, then `compose/check-functions.py` of `baseveo-infra` with the real services. For a pull request, it takes the branch of the same name in the other repositories, or their `main`
- Release (`.github/workflows/release.yml`, on every `v*.*.*` tag): the image for both architectures, then the GitHub release
- `go run ./tests/load`: the budgets of the contract on a real server, see `README.md`; the job `stack` only tries the tool
- Load (`.github/workflows/load.yml`, by hand): that measure whole, on GitHub's machines held to the size of both machines and on both architectures. A rehearsal: a missed budget does not fail it
- Runtimes (`.github/workflows/runtimes.yml`, each week): says when Deno or gVisor must be updated
- e2e (`.github/workflows/e2e.yml`, on every pull request): the tests of the SDK on a stack that the CLI starts, with this checkout
- DCO and Security: the same workflows as the other services

## Structure

- `cmd/functions/main.go`: start-up (root step, checks, probe), wiring, stop
- `internal/api`: routes, access rule, headers in and out
- `internal/service`: active versions, secrets, async calls, schedules, records, metrics
- `internal/sandbox`: `host.go` (privileges, cgroups), `process.go` (one gVisor sandbox), `manager.go` (which process takes a call), `spare.go` (sandboxes started ahead), `invoke.go` (one call), `inside.go` (first process of the sandbox), `permissions.go` (what Deno allows)
- `internal/egress`: the only way out of a sandbox
- `internal/postgres`: storage; `migrations/` is embedded, and a released file never changes
- `sandbox/`: the JavaScript around a function, in the sandbox
- `docker/`: seccomp and AppArmor profiles; `seccomp.py` writes `seccomp.json` from Docker's default
- `tests/`: the whole service in real sandboxes; the build tag `everypermission` removes the barrier of Deno there, to test gVisor alone

## Conventions

- A function is hostile code. Nothing it sends is trusted: its answer, headers, output and exit are limited and checked outside the sandbox.
- Fail closed: no isolation, no key or no valid settings means no call. Never run with less protection.
- A call is started once at most. Nothing retries it.
- Secrets and output of functions never go in the logs of the container.
- A new way out of the sandbox goes through `internal/egress` and gets its case in `tests/functions/fetch` or `tcp`.
- `docker/seccomp.json` and `docker/apparmor.profile` are copied in `baseveo-infra` (`compose/functions/`) and in `baseveo-cli`, whose tests compare them: change all three together.
- An update of gVisor or Deno in the `Dockerfile` is a change of its own, with its digests for both architectures.
