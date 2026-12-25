# baseveo-functions

The service that runs the edge functions of a Baseveo project, on port 8006. The contract is [`functions.md`](https://github.com/baseveo/baseveo-docs/blob/main/functions.md) of `baseveo-docs`: routes, settings, limits, errors.

`baseveo-infra` runs it on a server, and `baseveo-cli` on a developer's machine. The image is `ghcr.io/baseveo/baseveo-functions`.

## How a call runs

1. The gateway checks the credentials and forwards the call with the identity of the caller and the secret of this service.
2. The service applies the access rule of the active version, then takes a process of that version that is free, or starts one.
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
| `FUNCTIONS_ALLOWED_HOSTS` | any public host | the only names that functions reach with HTTP; `.example.com` allows every name below it |
| `FUNCTIONS_MAX_TIMEOUT` | `15m` | longest time that a function may ask for |
| `FUNCTIONS_MAX_CPU` | `30s` | longest CPU time |
| `FUNCTIONS_MAX_MEMORY_MIB` | `512` | most memory of one process |
| `FUNCTIONS_RETENTION` | `168h` | how long the records of calls are kept |

Give the container at least `FUNCTIONS_PROCESSES` × the memory of the functions, and 160 seconds to stop: the calls under way end first.

To replace the encryption key, put the new one first, restart, run `functions reencrypt` in the container, then remove the old one.

## Commands

`serve` (the default), `healthcheck`, `reencrypt`, `check-settings` (reads `function.json` files as a deployment would, for `baseveo functions check`), and `inside`, which is the first process of a sandbox.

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
