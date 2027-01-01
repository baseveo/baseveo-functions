# baseveo-functions

The service that runs the edge functions of a Baseveo project, on port 8006. The contract is [`functions.md`](functions.md): routes, settings, limits, errors.

`baseveo-infra` runs it on a server, and `baseveo-cli` on a developer's machine. The image is `ghcr.io/baseveo/baseveo-functions`.

## How a call runs

1. The gateway checks the credentials and forwards the call with the identity of the caller and the secret of this service.
2. The service applies the access rule of the active version, then takes a process of that version that is free, gives the version a sandbox started ahead, or starts one.
3. The process is Deno in a gVisor sandbox (`runsc`, `systrap`), without a network: a loopback and Unix sockets. `HTTP_PROXY` and `HTTPS_PROXY` lead to `internal/egress`, which resolves each name, checks every address and connects to the one it checked.
4. The answer is streamed. The process takes no other call before the work of `context.waitUntil` is over.

PostgreSQL holds the code, the versions, the settings, the encrypted secrets, the waiting calls and their records, in the schema `baseveo_functions`. Any number of instances can share it.

## The host

It needs Linux, cgroups v2, Docker 28.4 or later, and the rights of [`tests/docker-compose.yml`](tests/docker-compose.yml): no capability while it serves, `no-new-privileges`, `docker/seccomp.json` (Docker's default profile and the seven calls that gVisor needs) and, on Ubuntu and Debian, the AppArmor profile:

```bash
sudo apparmor_parser --replace docker/apparmor.profile
```

At start-up the service checks its privileges and runs one sandbox to the end. If the host cannot isolate a function, it stops and says why. It never runs a function with less.

It starts as root with `CHOWN`, `SETGID` and `SETUID`, only to give its cgroup to the user 65532. It then becomes that user for good.

## Settings

| Variable | Default | |
| --- | --- | --- |
| `DATABASE_URL` | required | a user that owns the schema `baseveo_functions` and nothing else |
| `GATEWAY_SECRET` | required | what the gateway sends with each request, at least 32 bytes |
| `ANON_KEY` | required | given to functions as `BASEVEO_ANON_KEY` |
| `FUNCTIONS_ENCRYPTION_KEYS` | required | `id:key` separated by commas, 32 bytes in base64 each; the first one encrypts |
| `GATEWAY_ADDRESS` | `gateway:8000` | where functions reach the project's API |
| `PORT` | `8006` | |
| `FUNCTIONS_PROCESSES` | `8` | processes at once, all functions together |
| `FUNCTIONS_SPARES` | `1` | how many of them are started ahead, for the next function that needs one; `0` for none |
| `FUNCTIONS_ALLOWED_HOSTS` | any public host | the only names that functions reach, with HTTP or a declared `tcp`; `.example.com` allows every name below it |
| `FUNCTIONS_MAX_TIMEOUT` | `15m` | longest time that a function may ask for |
| `FUNCTIONS_MAX_CPU` | `30s` | longest CPU time |
| `FUNCTIONS_MAX_MEMORY_MIB` | `512` | most memory of one process |
| `FUNCTIONS_RETENTION` | `168h` | how long the records of calls are kept |

Give the container at least `FUNCTIONS_PROCESSES` × the memory of the functions, and 160 seconds to stop: the calls under way end first.

To replace the encryption key, put the new one first, restart, run `functions reencrypt` in the container, then remove the old one.

## Commands

`serve` (the default), `healthcheck`, `reencrypt`, `check-settings` (reads `function.json` files as a deployment would, for `baseveo functions check`), and `inside`, which is the first process of a sandbox.

## Logs and metrics

The service logs one line per call. `request_id` is the `X-Request-Id` that the gateway gave to the client:

```
level=INFO msg="function called" function=hello version=3 trigger=request request_id=J4YV… status=200 failure="" cold=true waited=212ms duration=231ms cpu=95ms memory_bytes=48234496 output_bytes=0
level=WARN msg="function not called" function=hello version=3 trigger=request request_id=K7QA… reason=function_busy waited=5.001s
level=INFO msg="function secrets changed" function=hello by=service_role names=[TOKEN]
```

`GET /admin/metrics` answers in the text format of Prometheus, every name after `baseveo_functions_`:

| Metric | Labels | |
| --- | --- | --- |
| `calls_total` | `function`, `trigger`, `result` | `result` is `ok`, the error of the call, `function_busy` or `functions_unavailable` |
| `call_duration_seconds`, `call_wait_seconds` | `function` | histograms of the calls that started |
| `cold_starts_total`, `cpu_seconds_total` | `function` | |
| `processes`, `processes_busy`, `processes_spare`, `processes_maximum`, `processes_memory_bytes` | | now |
| `processes_started_total`, `processes_failed_total`, `processes_stopped_total` | | |
| `spares_used_total` | | cold starts that found a sandbox started ahead |
| `waiting_calls` | | now |
| `deployments_total`, `deployments_failed_total` | `reason`, for those that failed | |
| `refused_connections_total` | | destinations that functions may not reach |
| `calls_not_recorded_total` | | records or outputs left out to keep the memory bounded |

A label never takes a value that a caller chooses. The contract says [what is never in them](functions.md#operating), and the [guide](https://baseveo.com/docs/guides/edge-functions/watch/) has queries and alerts.

## Checks

```bash
make check                 # lint, unit tests, build
make test-integration      # needs BASEVEO_FUNCTIONS_TEST_DATABASE_URL, a disposable PostgreSQL
cd tests
docker compose build
APPARMOR_PROFILE=baseveo-functions docker compose up --detach
python3 check.py           # isolation, network, limits, every kind of call, stop: about 2 minutes
bash check-refusal.sh      # refuses to run when a protection is missing
docker compose down --volumes
```

The times that `check.py` prints are information. They are no measure of the budgets of the contract.

### Measuring the budgets

`tests/load` measures every budget of [`functions.md`](functions.md#budgets), and ends with 1 if one is missed or was not measured. Its report has the metrics of the release policy, the versions and the command.

1. Install the released images on a machine of its own, as the README of `baseveo-infra` says. In a Compose file added for this only, publish the gateway on the address of the private network, and give it a high `RATE_LIMIT_PER_MINUTE`: every call comes from one address.
2. From another machine of the same network, with `ssh` access to the first one:

```bash
export URL=http://10.0.0.2:8000 ANON_KEY=... SERVICE_ROLE_KEY=...
go run ./tests/load -machine reference -report report.json \
  -crash "ssh root@10.0.0.2 'kill -9 \$(docker inspect --format {{.State.Pid}} baseveo-functions-1)'" \
  -watch "ssh root@10.0.0.2 docker stats --no-stream"
```

It takes about 1 hour 45 minutes: 10,000 warm calls, as many signed in, 500 cold starts for each of the three cases of the contract (`cold`, `cold_quiet`, `cold_alone`), changes of version, 100 calls at once, one hour at the target rate, then a crash. `-duration 24h` is the endurance run. The times include the network between the two machines, so they are never better than what the contract counts. `docker kill` does not replace the `-crash` command: Docker does not start again what it was told to stop.

The workflow `load` rehearses all of this on GitHub's machines, without renting any: run it from the Actions tab before a measure that counts. Docker gets the processors and the memory of each machine, on amd64 and arm64. Those runners are shared and send the load themselves, so a missed budget is only named; a call, a deployment or a crash that goes wrong fails the run.

## Deno and gVisor

Both come from their publisher, at the version and the digests in the `Dockerfile`: gVisor from `storage.googleapis.com/gvisor`, Deno from `dl.deno.land`. The build stops if a digest differs. The base images are pinned by digest too. The Go modules are those of `go.mod`, checked against `go.sum`, and the Debian packages are those of the day of the release.

- **Known vulnerabilities**: `govulncheck` reads the Go code at each pull request and each week. `docker/check-runtimes.sh` runs each week: it fails if Deno has a published vulnerability, or if Deno or gVisor is over 30 days old while a newer one exists. Dependabot opens the other updates.
- **To update one**: change its version and its two digests in the `Dockerfile`, in a pull request of its own. The checks above run on both architectures.
- **A vulnerability that lets a function out of its sandbox**, or read what is not its own, needs a new Baseveo version at once: a server gets a new Deno or gVisor only with a new image. Until then an operator turns functions off. To report one, see [`SECURITY.md`](https://github.com/baseveo/.github/blob/main/SECURITY.md).
