# Edge Functions

The contract of Edge Functions for 1.0. It says what the gateway, the service `baseveo-functions`, the CLI, the SDK and Studio do.

A function is TypeScript or JavaScript that runs on the project's server, for what a browser must not do: receive a payment webhook, send an email, call an API with a secret.

```ts
export default async (request: Request, context: FunctionContext): Promise<Response> => {
  return Response.json({ hello: context.user?.id ?? 'visitor' })
}
```

An object with a `fetch` method, or a call to `Deno.serve(handler)`, works too: most functions written for Supabase or Deno only need their environment variables and their client changed.

## Decisions

1. **One sandbox per process.** Each process of a function is a pinned Deno inside its own gVisor sandbox (`runsc`, platform `systrap`, no KVM). The permissions of Deno are a second barrier, never the only one.
2. **No privileged launcher.** The service has no Docker socket, and no root process or Linux capability while it serves. A host that cannot isolate a function runs none, and says why.
3. **No network in the sandbox.** A function reaches the outside through a proxy of the service, which decides at the moment of the connection. There is no network to filter, so nothing to forget to filter.
4. **A process is reused, one call at a time.** Two calls never run in the same process at the same moment. Global variables stay from one call to the next, as on Supabase. A function can ask for a new JavaScript context for each call.
5. **PostgreSQL is the only state.** Code, versions, settings, encrypted secrets, waiting calls and records are in the schema `baseveo_functions`. No Redis, and no call has to return to the same instance.
6. **A version never changes.** Deploying and going back move one pointer, in one transaction. The access rule and the schedules are part of the version, so code and settings cannot be mixed.
7. **Fail closed, never replay.** Without isolation, key or valid settings, nothing runs. No component sends a call again by itself.

### Who is trusted

The authors of the functions of a project are trusted with that project's functions: the code can reveal the secrets it was given. They are not trusted with the server, the database, the keys of the platform or the secrets of another function. A project is one stack: running functions of unrelated customers in one service is out of scope.

## Calling a function

Every method on `/functions/v1/{name}` and `/functions/v1/{name}/...`. The function sees the path after its name, the query, the body as it was sent and the headers, except `Cookie`, the API key and those of the platform. A name matches `^[a-z][a-z0-9-]{0,62}$`. `admin`, `executions`, `healthz` and `readyz` are reserved.

### Who may call

Each version has one access rule:

| `access` | Needs | For |
| --- | --- | --- |
| `user`, the default | API key and signed-in user | what a user asks for |
| `key` | API key; a user token is optional | a public form |
| `public` | nothing | webhooks of other services |

- The gateway checks every credential that is meant for it, and refuses an invalid or expired one whatever the rule: a bad token never becomes an anonymous call.
- It then tells the service who calls. The service applies the rule of the exact version it is about to run. The gateway therefore holds no copy of the rules that could be late.
- A call with the `service_role` key passes every rule.
- A call without an API key reaches only `/functions/v1/{name}` and what is below. It has its own rate limit per address, 600 per minute by default. Its `Authorization` header belongs to the sender, such as a webhook provider: the gateway does not read it and the function gets it. A key of the project or a session of an application there is refused with 401, since it was sent by mistake.
- A browser may send the headers that every service accepts. An application's own headers are added with `CORS_ALLOWED_HEADERS`.

A webhook proves its origin with a signature that each provider computes in its own way, over the exact bytes sent. The function checks it, with its secret and the body, which arrives unchanged. A function with `public` that checks nothing is open to everyone: the CLI and Studio say so when they deploy it.

### What the function gets

`context` holds:

| Field | |
| --- | --- |
| `user` | the signed-in user (`id`, `role`, `aal`, `is_anonymous`, `user_metadata`, `app_metadata`) or `null`. The client cannot set it |
| `trigger` | `request`, `async`, `schedule` or `event` |
| `requestId`, `executionId`, `version` | the same as in the logs and the records |
| `scheduledFor` | the minute that a schedule meant |
| `waitUntil(promise)` | keeps the process until the promise is over: see [Work after the answer](#work-after-the-answer) |

- `BASEVEO_URL` and `BASEVEO_ANON_KEY` are always set. With the token of the caller, the function calls the API as that user, and row-level security applies.
- For a browser, that token is the access token it sent. For a [server-rendered application](https://github.com/Baseveo/baseveo-gateway#readme), auth gives the gateway an access token of 5 minutes at most for the call. The function never sees the session's credential or the application's key.
- The `service_role` key is never passed on, even when the caller used it. A function that needs it gets it as one of its secrets, by an explicit choice of the operator.
- A function has no direct access to the project's database: it would skip row-level security.
- Files deployed with the function are read at `./assets/`, such as a template or a font.

### Answers

The status, the body and the headers of the function are sent as they come, streams included, except:

- `Set-Cookie`, `Access-Control-*`, `Baseveo-*`, `X-Request-Id` and connection headers are removed. The CORS policy is the gateway's.
- `Baseveo-Function-Version` names the version that ran. `X-Request-Id` is the same in the logs of the gateway, the service and the function.

| Status | `error` | When |
| --- | --- | --- |
| 401, 403 | those of the gateway | missing or refused credentials |
| 404 | `function_not_found` | no such function, or it is disabled |
| 404 | `service_disabled` | the project does not run functions |
| 413 | `payload_too_large` | the body is too large |
| 429 | `function_busy` | the queue of this function is full, or the wait was too long |
| 500 | `function_error` | an error the function did not catch, before the headers |
| 502 | `function_crashed` | the process stopped, or its answer is not valid |
| 503 | `functions_unavailable` | the service is full, stopping, or cannot read its database or decrypt |
| 504 | `function_timeout` | the time or the CPU time is over |
| 508 | `function_loop` | functions called each other more than 4 times in a row |

An error answer never contains the message or the stack of the function: they are in its logs. Once the headers are sent, a failure cuts the connection, so the client never takes a partial body for a whole one. When a client leaves, the call is cancelled and its process stopped: an asynchronous call is for work that must go on.

429 and 503 mean that the function did not start. After a 502 or a 504 it may have done part of its work: the caller decides whether to try again.

A chain of functions that goes through the database (a function writes a row, its trigger calls the function again) is not counted: the author stops it, with a condition in the trigger.

### WebSocket

A function with the context `process` can accept a WebSocket with `Deno.upgradeWebSocket(request)`. The connection is one call: it holds its process and ends with the time limit, 150 seconds at most. For lasting connections, use [realtime](https://github.com/Baseveo/baseveo-realtime#readme).

## Calls that nobody waits for

### Work after the answer

`context.waitUntil(promise)` lets a function answer first and finish afterwards. The process takes no other call before that. Work that is neither awaited nor given to `waitUntil` stops: a process is frozen one second after its last call, and goes on with the next one. The time limit and the CPU limit cover both parts. If the promise fails, the call is recorded as `background_failed`. If the server stops suddenly, this work is lost: use an asynchronous call for what must be recorded.

### Asynchronous calls

With the header `Prefer: respond-async`, the answer is 202 `{"id", "status": "queued"}` once the call is written in PostgreSQL. It then runs with the identity and the token of its caller, up to the time limit of the version, 15 minutes at most.

- `GET /functions/v1/executions/{id}` tells the caller what became of it: status, version, `response_status`, times. The answer's body is not kept: a function stores its result where row-level security protects it. A call of a user is shown to that user only. For a call without user, the identifier is the proof.
- The body is at most 1 MiB. It is encrypted with the headers, and removed when the call ends.
- With the `service_role` key, `Baseveo-Run-At: 2027-01-31T08:00:00Z` chooses when the call runs, at most 30 days ahead.
- **A call runs at most once.** When its server stops in the middle, it is recorded as `failed` with `function_crashed`. Nothing runs it again: the author knows whether that is safe.
- A token has its own end. A call that waited longer than it sees `context.user`, but the API refuses the token.
- At most 10,000 calls of one function wait, with 256 MiB of bodies. Above, the answer is 429.

### Schedules

A version has up to 20 `schedules`: five cron fields, a time zone and a path. Each due minute makes one call, whatever the number of instances. A schedule is skipped while its previous call waits or runs, and minutes missed while the service was stopped are not made up. On the night when the clock moves forward, a call planned in the missing hour does not run. When it moves back, a call planned at a given hour runs once.

### Changes of the database

Two SQL functions, for the migrations of the project:

```sql
-- After each new order, calls the function "receipt" with {"type", "schema", "table", "record", "old_record"}.
CREATE TRIGGER receipt AFTER INSERT ON public.orders
  FOR EACH ROW EXECUTE FUNCTION baseveo_functions.call_on_change('receipt');

-- From another SQL function, with any JSON, now or later. Returns the execution's identifier.
SELECT baseveo_functions.call('reminder', '{"order": 12}', now() + interval '1 day');
```

- The call is written in the transaction of the change: rolled back with it, never lost once committed.
- `context.user` is `null`: the call comes from the database. Requests cannot use these two functions directly.
- They are for ordinary tables. On `storage.objects`, the trigger's name starts with `baseveo_call_` and it has no `WHEN`.
- A trigger whose function was deleted warns, and never blocks the write.
- The row that a trigger sends is removed from the call when it ends.
- A project cannot create its own cast to `json` or `jsonb`: writing the row would run it with the rights of the service. The casts of extensions work.

### Records

Asynchronous calls, schedules and events are always recorded. Requests are recorded when they fail or write something with `console`. A record has its function, version, trigger, status, error, user, times, CPU, memory and output. It never has a header, a body or a token, except what the function itself writes. Records are kept 7 days, and 10,000 per function.

## Network

| Destination | Rule |
| --- | --- |
| HTTP and HTTPS to public addresses | allowed; the operator can keep a list of allowed hosts instead |
| The project's API, at `BASEVEO_URL` | allowed, through the gateway like any client, in HTTP only: no tunnel |
| Other TCP, such as an external PostgreSQL or an SMTP server | only a name and port declared in the version's settings; the operator's list applies to them too |
| Private, local, link-local and metadata addresses, IPv4 and IPv6 | refused, always |
| The project's PostgreSQL and internal services, and every address of the service's own networks | refused, always |
| UDP, incoming connections | not available |

The proxy resolves the name, checks every address it got, and connects to the address it checked. A name that changes its address between the check and the connection gains nothing. A redirect is a new connection, checked in the same way. The public address of the server itself is a public address: a port that only the firewall of the hosting provider closes is open to functions. Close it on the server. For HTTPS, the proxy sees the host and the port, never the content.

## Isolation of a process

- Its own sandbox, read-only file system, 32 MiB of temporary files, no user of the host, no subprocess.
- It sees its own code and secrets, and nothing of the service, of the host or of another process. It writes nowhere outside its sandbox: it comes to fetch its calls from the service.
- Imports, from npm and JSR too, are resolved, locked and bundled when the function is deployed. A running function downloads no code.
- A process belongs to one version, with its settings and secrets. It is replaced when one of them changes, after one hour, above 80 % of its memory, and after any call that was cut.
- A sandbox may be started ahead, before a function needs it. Until then it holds no code and no secret. It gets those of one function, once, and serves only that function until it is destroyed. Its isolation and its limits are those of any other process.

### Reuse between calls

What a function puts in a global variable stays for the next call of the same process, which may be for another user. It is useful for a client or a cache, and dangerous for the data of a user: the guides say so first. The platform itself keeps nothing between calls: user, token, headers and body belong to the call.

With `"context": "request"`, each call gets a new JavaScript context, which is thrown away afterwards. It costs about 20 ms and its CPU on each call. A WebSocket needs `process`.

## Limits

| Limit | Default | A version may ask for |
| --- | ---: | --- |
| Memory per process, `memory_mib` | 256 MiB | 128 to 512 |
| CPU time per call, `cpu_milliseconds` | 2 s | up to 30 s |
| Time per call, `timeout_seconds` | 150 s | up to 15 minutes; a client that waits gets its answer in 150 s at most |
| Processes per function and instance, `processes` | 4 | up to the total of the service |
| Processes of all functions, per instance | 8 | |
| Sandboxes started ahead, per instance, among the 8 | 1, when there is room | |
| CPU per process | 1 core | |
| Frozen when idle, without CPU | 1 second | |
| Stop when idle | 5 minutes | |
| Request body | 10 MiB | |
| Body of an asynchronous call | 1 MiB; 256 MiB for all those that wait, per function | |
| One version: bundle, sources and files | 20 MiB, 1,000 files | |
| Waiting calls per function and instance | 100, for 5 s | |
| Declared TCP destinations, `tcp` | none | 16 |
| Outgoing connections per process | 32 | |
| Output kept per call | 256 KiB | |
| Secrets per function | 100, of 32 KiB each | |

The operator can change the maximums, and gives all functions together a total of memory, so that PostgreSQL and the other services keep their share. Limits count per instance: two instances accept twice as much.

Memory and CPU are limited by the host with cgroups v2, not by Deno. The CPU time of a call is measured from outside the sandbox, and a call that never yields is stopped too.

A sandbox started ahead leaves its place to a call that needs it. It serves the versions with the default memory, no `tcp` and the context `process`. The others start when they are called, as do those with a secret that Deno reads only at its start, such as `TZ`, `NODE_OPTIONS` or `HTTPS_PROXY`.

What functions send to the project's API has its own limit in the gateway, 60,000 requests per minute for all of them, instead of the limit of one client address.

## Settings

The settings of a version, all optional, in `baseveo/functions/<name>/function.json` for the CLI:

```json
{
  "access": "user",
  "context": "process",
  "tcp": ["db.example.com:5432"],
  "timeout_seconds": 150,
  "cpu_milliseconds": 2000,
  "memory_mib": 256,
  "processes": 4,
  "schedules": [{ "cron": "0 8 * * 1-5", "timezone": "Europe/Paris", "path": "/morning" }]
}
```

## Administration

Only with the `service_role` key, from a trusted server, or with a deploy key for some of them. Studio calls these routes from its own server. An access token never opens them.

| Route, under `/functions/v1/admin` | |
| --- | --- |
| `GET /functions`, `GET /functions/{name}` | functions, with their active version, settings and state |
| `PUT /functions/{name}` | uploads a version and activates it |
| `DELETE /functions/{name}` | deletes the function, its versions, secrets and records |
| `GET /functions/{name}/versions` | the versions, the newest first |
| `GET /functions/{name}/versions/{n}/source` | what was uploaded |
| `POST /functions/{name}/activate` with `{"version"}` | makes an earlier version active |
| `POST /functions/{name}/disable`, `.../enable` | stops and restores the calls |
| `GET /functions/{name}/secrets` | names, dates and fingerprints, never values |
| `PATCH /functions/{name}/secrets` with `{"secrets": {"KEY": "value"}}` | sets secrets, or removes those that are `null`: all or none |
| `GET /executions?function=&status=&trigger=&before=&limit=` | records, the newest first |
| `GET /executions/{id}` | one record, with its output |
| `GET /metrics` | metrics for Prometheus |

- **Upload**: `{"settings", "bundle", "typescript", "sources", "assets"}`. `bundle` is one module, `sources` are texts kept to be read again, `assets` are files in base64. The service checks names, paths, sizes and settings, then starts the bundle once in a sandbox. If one step fails, the active version does not move, and 400 `function_does_not_start` holds what the function wrote.
- **Two people at once**: with `If-Match: "3"`, a change applies only while version 3 is active, and with `If-None-Match: *` only while there is none. Otherwise the answer is 409 `version_conflict` and nothing changes.
- **Unknown result**: uploading the same thing again gives the same version, so a lost answer can be asked for again.
- **Every instance follows** in 5 seconds. A call uses the version chosen when it was accepted, until its end.
- Versions are numbers from 1. The last 10 are kept, and always the active one.
- The bundle is made by the CLI, with the Deno of the functions image. Studio can edit a function that imports nothing.
- The paths of `sources` start at `baseveo/functions/`: `hello/index.ts`, `hello/function.json`, `_shared/mail.ts`, `deno.json`, `deno.lock`. Those of `assets` start at the function's `assets/`. The CLI and Studio both follow this, so that `baseveo functions download` brings back what either deployed.

### Deploy keys

A CI deploys without the `service_role` key, which opens the whole project. It has a deploy key, one of `FUNCTIONS_DEPLOY_KEYS` in the settings of the gateway: `name:key`, two keys for one name while one replaces the other.

- It opens these routes: `GET /functions`, `GET` and `PUT /functions/{name}`, `GET .../versions`, `POST .../activate`. The other ones answer 403: a deploy key reads no source, secret, record or metric, and stops or deletes nothing.
- It goes in the `apikey` header. Everywhere else, in the URL, for a call or for another service, it is an unknown key: 401.
- The service logs which key made a version active.
- **What it still gives**: whoever deploys a function chooses code that reads the secrets of that function. If one of them is the `service_role` key, the deploy key leads to it. Protect the branch that deploys as you protect these secrets.

### Secrets

- Encrypted with AES-256-GCM. The function, the name and the key's identifier are part of what is authenticated, so a value cannot be moved to another function.
- The keys are in `FUNCTIONS_ENCRYPTION_KEYS`, outside the database and its backups: one active key, and earlier ones to read with. The command `reencrypt` encrypts everything again with the active key; it can be stopped and started again.
- A secret belongs to the function, not to a version. Going back to an earlier version uses the secrets of today: a removed secret does not come back. Secrets can be set before the first deployment.
- Changing a secret replaces the processes of the function. Names that start with `BASEVEO_` or `DENO_` are refused.
- A restored backup needs its keys. Without them, the functions that have secrets answer 503, and the others run.
- A restored backup also brings back the calls that waited when it was made: some may already have run.

## Tools

**The CLI** keeps the functions of a project in `baseveo/functions/`, in git: `<name>/index.ts`, `<name>/function.json`, `<name>/assets/`, `_shared/`, `deno.json` and `deno.lock`.

- `new`, `serve`, `deploy`, `list`, `versions`, `rollback`, `secrets`, `logs`, `enable`, `disable`, `download` and `delete` act on the local stack, or with `--remote` on a server.
- The local stack isolates functions as a server does. `<name>/.env` holds the local secrets: git ignores it, and it is never sent to a server.
- `deploy --remote` shows what changes and asks first, refuses packages that `deno.lock` does not pin, and bundles everything before the first change.

- When it deploys everything, `deploy --remote` names the functions of the server that the project does not have. It deletes none.
- `check` needs no server and no key: it reads the settings with the rules of the service, and bundles the code with the packages that `deno.lock` pins. It does not run it.

**From Git**, a CI runs `check` on each pull request and `deploy --remote --yes` on the branch that goes live. `Baseveo/baseveo-cli` is a GitHub Action that does both; another CI needs the CLI and Docker. Deploying the same files again changes nothing. After a rollback, the next deployment brings back what Git holds: revert the commit too.

**The SDK** has `functions.invoke`, `stream`, `enqueue` and `execution`, also for server-rendered applications. It never sends a call twice, and never sends one without its user when the session cannot be renewed. Inside a function, `createClient({ accessToken })` acts as the caller.

**Studio** lists, edits, tries and goes back, sets secrets and shows the logs. It never shows the answer of a function as a page of its own: its server adds a `sandbox` policy.

## Operating

- **The host**: Linux with cgroups v2 and Docker 28.4 or later; on Ubuntu and Debian, one AppArmor profile to load. The service proves the isolation when it starts, with a real sandbox. The README of `baseveo-infra` has the commands.
- **Off by choice**: functions belong to no profile. A project turns them on with their overlay and the secret `FUNCTIONS_SERVICE_SECRET`, or does not run the service and needs none of this.
- **Logs**: one structured line per call (request ID, version, result, cold or warm, wait, duration, CPU, memory) in the logs of the service, also for a call that did not start, with the reason. One line per change of the administration, with the key that made it and the names of secrets, never their values.
- **One request ID** follows a call: the gateway gives it to the client in `X-Request-Id`, and it is in the line of the call, in its record and in `context.requestId` of the function.
- **What is never in the logs or the metrics**: a token, a header, a path, a query, a body, a secret, or what a function wrote. The output of functions is only in the records, since it may hold data of users: the service does not search it for secrets. A function that writes a secret puts it there, for whoever holds the `service_role` key, until the record is deleted.
- **Metrics**: calls by result, their duration, wait, cold starts and CPU time; processes, their maximum and their memory; waiting calls, refused connections, deployments that worked or failed. Their labels are names of functions that exist and values that the service chooses. They count for one instance, from its start.
- **Nothing waits for them**: a request does not wait for its record, nor for a reader of the metrics. While PostgreSQL is away, an instance keeps at most 2,000 ended calls to write and as many that arrive, and 32 MiB of what requests wrote. The rest is left out, and `baseveo_functions_calls_not_recorded_total` counts it.
- **`GET /functions/v1/healthz`** says that the service lives. **`GET /functions/v1/readyz`** says that it can read its database and decrypt.
- **PostgreSQL away**: functions that are already known keep running for 30 seconds, then the answer is 503.
- **`baseveo doctor`** checks the host.
- **Stopping**: no new call, then up to 150 seconds for those under way.

## Budgets

Approved for two machines. The reference one has 4 vCPU, 8 GiB of memory and an NVMe disk. The small one has 2 vCPU, 4 GiB and an SSD, with at most 3 processes, one of them started ahead, and 768 MiB for all functions. Isolation is the same on both.

Time from the gateway's reception to the last byte, waiting included, for a function that returns 1 KiB of JSON:

| | Reference p50 / p95 / p99 | Small p50 / p95 / p99 |
| --- | ---: | ---: |
| Warm, API key | 5 / 15 / 30 ms | 8 / 25 / 50 ms |
| Warm, signed in | 10 / 25 / 50 ms | 15 / 40 / 80 ms |
| Cold, API key | 100 / 300 / 500 ms | 200 / 500 / 900 ms |
| Cold on a quiet server, API key | 100 / 300 / 500 ms | 200 / 500 / 900 ms |
| Cold without a sandbox started ahead, API key | 400 / 600 / 900 ms | 800 / 1000 / 1600 ms |
| Successful calls per second, for 60 minutes | 500 | 150 |

The three cold lines are three cases:

- **Cold**: starts one after the other, faster than sandboxes can be started ahead.
- **On a quiet server**: a second of rest before each call. It is the usual case, and the slowest start: the caches are cold.
- **Without a sandbox started ahead**: what a version gets when [a spare cannot serve it](#limits), or when no place is free for one. Measured on a quiet server, with a function that declares a `tcp` destination.

On both: less than 0.1 % of internal errors at that load, back to it 5 seconds after a crash, no growth of memory or processes in 24 hours, and the other services still answer when functions are overloaded.

A budget that is not met is a failure. Changing it needs a written reason, an approval and a new run. The isolation is never lowered to meet one.

### What is measured, and what is not

The first pull requests were checked in GitHub Actions, on amd64 and arm64: the sandbox starts without privileges, the escapes tried are refused, limits hold, nothing is left behind. Those machines are shared, so their times are information, not a result: about 1 ms warm, 17 to 27 ms with a new context, 140 to 220 ms (p50) for a sandbox that starts while several others do, and 34 to 65 MiB for each one.

A trial on a rented amd64 server of 4 vCPU and 8 GB, on 27 December 2026, is why one sandbox starts ahead. Its 200 cold starts for each case are too few for a result:

| p50 / p95 / p99 | None ahead | One ahead |
| --- | ---: | ---: |
| Cold | 159 / 245 / 264 ms | 67 / 132 / 141 ms |
| Cold on a quiet server | 303 / 351 / 354 ms | 25 / 36 / 42 ms |

Before 1.0, still to do: **measures on rented machines**, both architectures and both sizes, with the load generator on another machine: at least 10,000 warm calls and 500 cold starts for each line, 60 minutes at the target rate, 100 calls at once, then 24 hours. Versions, commands and raw results are kept. The cold lines are the ones at risk.

## Out of scope for 1.0

- Running a failed call again by itself. The records and `baseveo_functions.call` let a project decide.
- Other languages, and functions in several regions.
- A server or Studio that connects to a Git repository by itself: the CI of the project deploys.
- Triggers on users of auth: call the function from the application after the sign-up.
- Secrets shared by all functions of a project.
- One service for unrelated customers.
