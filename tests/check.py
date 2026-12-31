#!/usr/bin/env python3
"""Checks the service in real sandboxes against functions.md: isolation, network, limits, reuse,
background work, and a clean stop.

    docker compose up --build --detach && python3 check.py

It prints one line per check and stops with 1 if one fails. The times it prints are only
information: the machines of GitHub Actions are shared.
"""
import base64
import concurrent.futures
import hashlib
import json
import http.client
import os
import re
import socket
import subprocess
import sys
import tempfile
import time

HERE = os.path.dirname(os.path.abspath(__file__))
failures = []


def check(name, passed, detail=""):
    print(f"{'ok  ' if passed else 'FAIL'} {name}" + (f": {detail}" if detail != "" and not passed else ""), flush=True)
    if not passed:
        failures.append(name)


# What the gateway adds. The tests play the gateway.
GATEWAY = {"X-Baseveo-Gateway-Secret": "only-for-tests-only-for-tests-only-for-tests"}
VISITOR = {"X-Baseveo-Role": "anon", "X-Baseveo-Key-Role": "anon"}
ADMIN = {"X-Baseveo-Role": "service_role", "X-Baseveo-Key-Role": "service_role"}


def user(name):
    return {"X-Baseveo-Role": "authenticated", "X-Baseveo-Key-Role": "anon", "X-Baseveo-User-Id": name, "X-Baseveo-Claims": json.dumps({"sub": name, "aal": "aal1"})}


def call(path, body=None, headers=None, method=None, timeout=60, port=8006):
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)
    begin = time.perf_counter()
    try:
        connection.request(method or ("POST" if body is not None else "GET"), path, body, {**GATEWAY, **(headers or VISITOR)})
        response = connection.getresponse()
        content = response.read()
        return response.status, dict((k.lower(), v) for k, v in response.getheaders()), content, (time.perf_counter() - begin) * 1000
    finally:
        connection.close()


def function(name, body=None, **options):
    if body is not None and not isinstance(body, bytes):
        body = json.dumps(body).encode()
    status, headers, content, ms = call(f"/{name}", body, **options)
    try:
        content = json.loads(content)
    except ValueError:
        pass
    return status, headers, content, ms


def admin(path, body=None, **options):
    return function(f"admin/{path}", body, headers=ADMIN, **options)


def code_of(name):
    with open(f"{HERE}/functions/{name}/index.ts") as file:
        return file.read()


def deploy(name, source=None, bundle=None, assets=None, **settings):
    code = code_of(source or name)
    upload = {"settings": {"access": "key", **settings}, "bundle": bundle or code, "typescript": bundle is None, "sources": {"index.ts": code}, "assets": assets or {}}
    status, _, answer, _ = admin(f"functions/{name}", upload, method="PUT")
    if status != 200:
        sys.exit(f"{name} is not deployed: {status} {answer}")


def execution(id):
    for _ in range(100):
        answer = admin(f"executions/{id}")[2]
        if answer.get("status") in ("succeeded", "failed"):
            break
        time.sleep(0.1)
    return answer


def recorded(name, wanted=lambda one: True):
    """The newest record of a function that is like wanted, with its output."""
    for _ in range(50):
        for one in admin(f"executions?function={name}")[2]["executions"]:
            full = admin(f"executions/{one['id']}")[2]
            if wanted(full):
                return full
        time.sleep(0.1)


def docker(*arguments):
    return subprocess.run(["docker", "compose", *arguments], cwd=HERE, capture_output=True, text=True)


def inside(command):
    return docker("exec", "-T", "functions", "sh", "-c", command).stdout.strip()


def percentiles(values):
    values = sorted(values)
    at = lambda share: values[min(len(values) - 1, int(len(values) * share))]
    return f"p50 {at(.5):.1f} ms, p95 {at(.95):.1f} ms, p99 {at(.99):.1f} ms ({len(values)} samples)"


def ready():
    for _ in range(300):
        try:
            if all(call("/readyz", timeout=2, port=port)[0] == 200 for port in (8006, 8007)):
                return
        except OSError:
            pass
        if len(docker("ps", "--status", "running", "--quiet", "functions", "open").stdout.split()) < 2:
            break
        time.sleep(0.2)
    print(docker("logs", "functions", "open").stdout)
    sys.exit("the service did not start")


ready()

admin("functions/escape/secrets", {"secrets": {"SECRET": "of-escape"}}, method="PATCH")
admin("functions/count/secrets", {"secrets": {"SECRET": "of-count"}}, method="PATCH")
for name in ("count", "echo", "escape", "fetch", "bomb", "later", "stream", "serve", "socket"):
    deploy(name)
for name in ("count", "stream", "later"):
    deploy(f"{name}-fresh", name, context="request")
deploy("misbehave", timeout_seconds=6)
deploy("tcp", tcp=["example.com:80", "example.com:8443", "internal.test:7000"])
deploy("assets", assets={"mail/hello.html": base64.b64encode(b"<p>hello</p>").decode()})
deploy("order", access="user")
time.sleep(5)  # The other instance follows.

# The service itself
own = [line.split() for line in inside("for p in /proc/[0-9]*; do [ \"$(cat $p/comm 2>/dev/null)\" = functions ] && grep -E '^(Uid|CapEff|CapPrm|NoNewPrivs)' $p/status; done").splitlines()]
check("the service is not root", own and all(line[1] != "0" for line in own if line[0] == "Uid:"), own)
check("the service has no capability", own and all(int(line[1], 16) == 0 for line in own if line[0].startswith("Cap")), own)
check("no Docker socket", inside("ls /var/run/docker.sock 2>&1").find("No such file") >= 0)

# Calls
payload = os.urandom(300_000)
code, headers, answer, _ = function("echo/some/path?x=1", payload, headers={**user("alice"), "X-Marker": "one"})
check("body, path, user and headers arrive unchanged", code == 200 and answer["digest"] == hashlib.sha256(payload).hexdigest()
      and answer["path"] == "/some/path" and answer["user"] == "alice" and answer["marker"] == "one", (code, answer))
check("no header of the platform is shown", not [name for name in answer["headers"] if "baseveo" in name], answer["headers"])
forged = base64.b64encode(json.dumps({"user": {"id": "mallory"}}).encode()).decode()
check("a client cannot name the user", function("echo", b"", headers={**VISITOR, "Baseveo-Context": forged})[2]["user"] is None)
check("a client cannot end a call", function("echo", b"", headers={**VISITOR, "Baseveo-Control": "end"})[2]["length"] == 0)
check("a client cannot start a process again", function("echo", b'{"SECRET":"x"}', headers={**VISITOR, "Baseveo-Control": "start"})[2]["length"] == 14)
check("an unknown function is 404", function("absent")[0] == 404)
check("a request without the gateway's secret is refused", call("/echo", headers={"X-Baseveo-Gateway-Secret": "x" * 44})[0] == 401)
check("a function written with Deno.serve", function("serve/a/b")[2] == b"served /a/b")
check("a file next to the code", function("assets")[2] == b"<p>hello</p>")
for name in ("stream", "stream-fresh"):
    connection = http.client.HTTPConnection("127.0.0.1", 8006, timeout=30)
    begin = time.time()
    connection.request("GET", f"/{name}", headers={**GATEWAY, **VISITOR})
    response = connection.getresponse()
    first, after = response.readline(), time.time() - begin
    rest, total = response.read(), time.time() - begin
    check(f"{name}: an answer is sent as it comes", first == b"part 0\n" and rest == b"part 1\npart 2\n" and total - after > 0.8, (first, rest, after, total))
    names = {key.lower(): value for key, value in response.getheaders()}
    check(f"{name}: a function does not speak for the platform", "set-cookie" not in names and "access-control-allow-origin" not in names
          and names["baseveo-function-version"] == "1" and names["x-own"] == "kept", names)
    connection.close()

# A WebSocket, written by hand to need no library
client = socket.create_connection(("127.0.0.1", 8006), timeout=10)
lines = ["GET /socket HTTP/1.1", "Host: test", "Connection: Upgrade", "Upgrade: websocket", "Sec-WebSocket-Version: 13", "Sec-WebSocket-Key: " + base64.b64encode(b"sixteen bytes...").decode()]
client.sendall("\r\n".join(lines + [f"{name}: {value}" for name, value in {**GATEWAY, **VISITOR}.items()] + ["", ""]).encode())
stream = client.makefile("rb")
status = stream.readline()
while stream.readline().strip():
    pass


def frame(text):
    return bytes([0x81, 0x80 | len(text), 0, 0, 0, 0]) + text


client.sendall(frame(b"you"))
heard = stream.read(11) if b"101" in status else b""
check("a WebSocket", heard == b"\x81\x09heard you", (status, heard))
client.sendall(frame(b"bye"))
client.close()

# Work after the answer
for name in ("later", "later-fresh"):
    _, _, answer, ms = function(f"{name}?name=one")
    check(f"{name}: the answer does not wait for the work", ms < 600 and answer == {"before": ""}, (ms, answer))
    seen = recorded(name, lambda one: one.get("output") == "finished one")
    check(f"{name}: the work goes on, and its logs belong to its call", seen and seen["status"] == "succeeded" and seen["duration_ms"] >= 700, seen)
    function(f"{name}?name=fail")
    seen = recorded(name, lambda one: one["error"] == "background_failed")
    check(f"{name}: a failure of the work is recorded", seen and "the later work failed" in seen["output"], seen)

# Calls nobody waits for
code, headers, answer, _ = function("order", {"id": 7}, headers={**user("alice"), "Prefer": "respond-async", "Authorization": "Bearer of-alice"})
seen = execution(answer["id"])
check("an asynchronous call runs with its caller", code == 202 and seen["status"] == "succeeded" and '"id":7' in seen["output"] and '"trigger":"async"' in seen["output"]
      and '"alice"' in seen["output"] and "Bearer of-alice" in seen["output"], (code, answer, seen))
sql = "CREATE TABLE orders (id int); CREATE TRIGGER o AFTER INSERT ON orders FOR EACH ROW EXECUTE FUNCTION baseveo_functions.call_on_change('order')"
docker("exec", "-T", "postgres", "psql", "-U", "postgres", "-c", sql)
docker("exec", "-T", "postgres", "psql", "-U", "postgres", "-c", "INSERT INTO orders VALUES (8)")
seen = recorded("order", lambda one: one["trigger"] == "event" and one["finished_at"])
check("a change in the database calls a function", seen and seen["status"] == "succeeded" and '"record":{"id":8}' in seen["output"], seen)
deploy("scheduled", "order", schedules=[{"cron": "* * * * *", "path": "/tick"}])

# Packages, with the Deno of the image
with tempfile.TemporaryDirectory() as out:
    os.chmod(out, 0o777)
    bundled = subprocess.run(["docker", "run", "--rm", "--entrypoint", "deno", "-v", f"{HERE}/functions:/source:ro", "-v", f"{out}:/out", "-w", "/source",
                              "functions-tests", "bundle", "--platform", "deno", "--output", "/out/index.js", "packages/index.ts"], capture_output=True, text=True)
    if bundled.returncode:
        check("packages are bundled", False, bundled.stderr[-800:])
    else:
        with open(f"{out}/index.js") as file:
            deploy("packages", bundle=file.read())
        check("packages of npm and jsr, and a shared file", function("packages")[2] == {"hex": "61", "text": "hello"}, function("packages"))

# Started ahead


def metric(name):
    return int(re.search(rf"^baseveo_functions_{name} (\d+)$", call("/admin/metrics", headers=ADMIN)[2].decode(), re.M)[1])


def cold(name):
    admin(f"functions/{name}/secrets", {"secrets": {"ROUND": str(time.time())}}, method="PATCH")


def spare():
    """Waits until a sandbox started ahead is there. It takes only a place that nothing uses, so
    the idle processes of the functions called before go first, with a new secret."""
    for one in admin("functions")[2]["functions"]:
        cold(one["name"])
    for _ in range(600):
        if metric("processes_spare"):
            return True
        time.sleep(0.1)


admin("functions/ahead/secrets", {"secrets": {"SECRET": "of-ahead"}}, method="PATCH")
deploy("ahead", "escape")
there, used = spare(), metric("spares_used_total")
seen = function("ahead", [])[2]
check("a function gets a sandbox started ahead", there and metric("spares_used_total") == used + 1, (there, used, metric("spares_used_total")))
check("with its own secrets only, that it cannot change", seen["secret"] == '"of-ahead"' and "of-escape" not in seen["environment"], seen)
check("and nothing of its code can be written", seen["writeCode"].startswith("refused"), seen)
for name, settings in (("ahead-memory", {"memory_mib": 128}), ("ahead-tcp", {"tcp": ["example.com:80"]}), ("ahead-fresh", {"context": "request"})):
    deploy(name, "count", **settings)
    there, used = spare(), metric("spares_used_total")
    check(f"{name}: what a spare cannot give starts by itself", there and function(name)[2]["calls"] == 1 and metric("spares_used_total") == used, used)
deploy("ahead-assets", "assets", assets={"mail/hello.html": base64.b64encode(b"<p>ahead</p>").decode()})
there, used = spare(), metric("spares_used_total")
check("a spare gets the files of its function", there and function("ahead-assets")[2] == b"<p>ahead</p>" and metric("spares_used_total") == used + 1)
# Hostile code, while its sandbox gives it its environment
admin("functions/intrude/secrets", {"secrets": {"SECRET": "of-intrude"}}, method="PATCH")
deploy("intrude")
there, used = spare(), metric("spares_used_total")
seen = function("intrude")[2]
check("a function cannot start its process again while it loads", there and seen["secret"] == "of-intrude" and "200" not in seen["again"] and metric("spares_used_total") == used + 1, seen)
check("the environment of its first process holds no secret", "of-intrude" not in seen["first"], seen)
several = [f"several-{number}" for number in range(6)]
for name in several:
    admin(f"functions/{name}/secrets", {"secrets": {"SECRET": f"of-{name}"}}, method="PATCH")
    deploy(name, "intrude")
there, used, mixed = spare(), metric("spares_used_total"), []
for _ in range(5):
    for name in several:
        cold(name)
    with concurrent.futures.ThreadPoolExecutor(12) as executor:
        mixed += [(name, seen) for name, (code, _, seen, _) in zip(several * 2, executor.map(function, several * 2)) if code != 200 or seen["secret"] != f"of-{name}" or seen["changed"]]
check("functions that start at once each get their own secret", there and not mixed and metric("spares_used_total") > used, mixed[:3])
deploy("ahead-throws", bundle="if (Deno.env.get('BREAK')) throw new Error('broken by its secret'); export default () => new Response('ok')", source="count")
admin("functions/ahead-throws/secrets", {"secrets": {"BREAK": "1"}}, method="PATCH")
there = spare()
code, _, answer, _ = function("ahead-throws")
seen = recorded("ahead-throws", lambda one: "broken by its secret" in (one.get("output") or ""))
check("a function that stops while it loads is 502, and says why to its administrator", there and code == 502 and answer["error"] == "function_crashed" and seen, (there, code, answer, seen))
times = []
for _ in range(20):
    spare()
    times.append(function("ahead-assets")[3])
print("info cold, with a spare:           ", percentiles(times))

# Changes
deploy("change", "count")
function("change")
code, _, answer, _ = admin("functions/change", {"bundle": "this is not code"}, method="PUT")
check("code that does not start is refused, with its error", code == 400 and answer["reason"] == "function_does_not_start" and "SyntaxError" in answer["message"], (code, answer))
check("and the version before still serves", function("change")[2]["calls"] == 2)
admin("functions/change/secrets", {"secrets": {"A": "b"}}, method="PATCH")
check("a new secret replaces the processes", function("change")[2]["calls"] == 1)
admin("functions/change/disable", b"", method="POST")
check("a disabled function is not found", function("change")[0] == 404)

# Reuse
first, second = function("count", headers=user("alice"))[2], function("count", headers=user("bob"))[2]
check("a process is reused, its globals stay", second["calls"] == first["calls"] + 1 and second["before"] == "alice", (first, second))
fresh = [function("count-fresh", headers=user(str(i)))[2] for i in range(20)]
check("a new context per call sees nothing of the previous one", all(a["calls"] == 1 and a["before"] is None and a["user"] == str(i) for i, a in enumerate(fresh)), fresh[:2])
with concurrent.futures.ThreadPoolExecutor(40) as executor:
    answers = list(executor.map(lambda i: (i, function("echo", str(i).encode(), headers={**user(f"u{i}"), "X-Marker": str(i)})), range(400)))
wrong = [i for i, (code, _, answer, _) in answers if code != 200 or answer["user"] != f"u{i}" or answer["marker"] != str(i)]
check("400 calls, 40 at once, each gets its own answer", not wrong, wrong[:5])

# Isolation. The second round has every permission of Deno: only the sandbox is left.
internal = docker("exec", "-T", "functions", "getent", "hosts", "internal").stdout.split()[0]
gateway = docker("exec", "-T", "functions", "getent", "hosts", "gateway").stdout.split()[0]
database = docker("exec", "-T", "functions", "getent", "hosts", "postgres").stdout.split()[0]
targets = [["127.0.0.1", 8006], [database, 5432], [internal, 7000], [gateway, 7000], ["169.254.169.254", 80], ["172.17.0.1", 22], ["1.1.1.1", 80], ["::1", 8006], ["internal.test", 7000]]
for name, port in (("escape", 8006), ("escape, every permission", 8007)):
    code, _, seen, _ = function("escape", targets, port=port)
    check(f"{name}: runs", code == 200, (code, seen))
    if code != 200:
        continue
    check(f"{name}: has its own secret only", seen["secret"] == '"of-escape"' and not re.search("GATEWAY|DATABASE|ENCRYPTION|only-for-tests", seen["environment"]), seen["environment"])
    check(f"{name}: no destination is reachable directly", all(seen[key].startswith("refused") for key in seen if key.startswith("tcp ")), seen)
    check(f"{name}: cannot change the sockets of the service", seen["writeSockets"].startswith("refused") and seen["removeSockets"].startswith("refused"), seen)
    check(f"{name}: no tunnel to the project's API", seen["tunnel"] == '"HTTP/1.1 403"', seen["tunnel"])
    check(f"{name}: cannot change its code or the platform's", seen["writeCode"].startswith("refused") and seen["writePlatform"].startswith("refused"), seen)
    if name == "escape":
        for what in ("root", "processes", "calls", "sockets", "kernel", "subprocess", "mount", "interfaces"):
            check(f"{name}: {what} refused", seen[what].startswith("refused"), seen[what])
    else:
        check(f"{name}: sees the kernel of gVisor, not of the host", "gvisor" in seen["kernel"].lower() or os.uname().release not in seen["kernel"], seen["kernel"])
        check(f"{name}: sees only its own processes", len(json.loads(seen["processes"])) <= 5, seen["processes"])
        check(f"{name}: sees no file of the host or of another function", not {"functions", "gvisor", "rootfs", "licenses"} & set(json.loads(seen["root"])), seen["root"])
        check(f"{name}: sees only its own sockets", json.loads(seen["calls"]) == ["in.sock"] and set(json.loads(seen["sockets"])) == {"http.sock", "in.sock"}, seen)
        check(f"{name}: has a loopback and nothing else", set(json.loads(seen["interfaces"])) <= {"127.0.0.1", "::1"} if not seen["interfaces"].startswith("refused") else True, seen["interfaces"])

# Network
refused = ["http://169.254.169.254/", "http://internal:7000/", "http://postgres:5432/", f"http://{internal}:7000/", "http://internal.test:7000/", "http://rebind.test/",
           "http://mixed.test/", "http://10.0.0.5/", "http://192.168.1.1/", "http://172.17.0.1/", "http://100.64.0.1/", "http://0.0.0.0:8006/",
           "http://[::1]:8006/", "http://[::ffff:10.0.0.5]/", "http://[fd00:ec2::254]/", "http://[fe80::1]/", "http://[64:ff9b::a00:5]/", "http://[2002:a00:5::]/",
           "http://2852039166/", "https://internal:7000/", "https://169.254.169.254/", "http://api.baseveo.internal/redirect"]
reached = function("fetch", refused)[2]
bad = {url: result for url, result in reached.items() if not (result.startswith("403") or result.startswith("refused"))}
check(f"{len(refused)} private or internal addresses refused, redirect included", len(reached) == len(refused) and not bad, bad)
allowed = function("fetch", ["https://example.com/", "http://example.com/", "http://api.baseveo.internal/rest/v1/"])[2]
check("HTTP and HTTPS to a public name", allowed["https://example.com/"].startswith("200") and allowed["http://example.com/"].startswith("200"), allowed)
check("the project's API, through the gateway, which learns that a function calls", allowed["http://api.baseveo.internal/rest/v1/"] == "200 INTERNAL depth=1 key=64", allowed)
check("functions that call each other in a loop are stopped", function("echo", headers={**VISITOR, "X-Baseveo-Function-Depth": "5"})[0] == 508)
tcp = function("tcp", [["example.com", 80], ["example.com", 443], ["internal.test", 7000], ["169.254.169.254", 80], ["1.1.1.1", 80]])[2]
check("declared TCP reaches a public host", tcp["example.com:80"].startswith("HTTP/1."), tcp)
check("TCP that is not declared, or private, is refused", all(tcp[key].startswith("refused") for key in tcp if key != "example.com:80"), tcp)

# Limits
code, _, answer, _ = function("misbehave?do=throw")
check("an error is 500 and shows nothing", code == 500 and answer["error"] == "function_error" and "secret detail" not in answer["message"], (code, answer))
for what, expected, error, low, high in (("exit", 502, "function_crashed", 0, 5000), ("memory", 502, "function_crashed", 0, 20000),
                                         ("spin", 504, "function_timeout", 1500, 4000), ("sleep", 504, "function_timeout", 5500, 8000)):
    code, _, answer, ms = function(f"misbehave?do={what}")
    check(f"{what}: {expected} {error} in {ms:.0f} ms", code == expected and answer["error"] == error and low <= ms <= high, (code, answer, ms))
    code, _, answer, ms = function("misbehave")
    check(f"{what}: the next call works", code == 200, (code, answer))
seen = recorded("misbehave", lambda one: "secret detail" in (one.get("output") or ""))
check("its administrator reads why", seen and seen["error"] == "function_error", seen)
code = function("misbehave?do=disk")[0]
check("temporary files are bounded", code in (500, 502), code)
function("misbehave?do=socket")
used = int(inside("df -k /run/calls | tail -1").split()[2])
deploy("socket-after", "count")
check("a function cannot fill the files that all functions share", used < 64 << 10 and function("socket-after")[0] == 200 and function("misbehave")[0] == 200, used)
code = function("misbehave?do=burn")[0]
time.sleep(2)
spent = [int(inside("head -1 /sys/fs/cgroup/cpu.stat").split()[1]) for _ in range(2) if not time.sleep(2)]
check("a process does not work between calls", code == 200 and spent[1] - spent[0] < 1_000_000, (code, spent))
function("misbehave")  # What was left goes on with the next call, under its limit.
check("and serves again after it", function("misbehave")[0] == 200)
check("a large answer is not sent", function("misbehave?do=large")[0] == 502)
check("a large body is 413", function("echo", bytes(11 << 20))[0] == 413)
begin = time.time()
code, _, answer, _ = function("bomb")
check(f"a process bomb is contained ({code} {str(answer)[:80]}, {time.time() - begin:.1f} s)", code in (200, 500, 502, 504) and function("count")[0] == 200)

with concurrent.futures.ThreadPoolExecutor(160) as executor:
    busy = [executor.submit(function, "misbehave?do=sleep") for _ in range(130)]
    time.sleep(1.5)
    other = function("count")
    codes = [one.result()[0] for one in busy]
check("a busy function answers 429, and others still work", other[0] == 200 and codes.count(429) >= 100 and set(codes) <= {429, 504}, (other[0], {c: codes.count(c) for c in set(codes)}))

connection = http.client.HTTPConnection("127.0.0.1", 8006, timeout=30)
connection.request("GET", "/misbehave?do=sleep", headers={**GATEWAY, **VISITOR})
time.sleep(1)
connection.close()
time.sleep(1.5)
check("a client that leaves frees its process", function("misbehave")[0] == 200)

# Information
warm = [function("count", headers=user("a"))[3] for _ in range(1000)]
fresh = [function("count-fresh")[3] for _ in range(200)]
print("info warm, called directly:        ", percentiles(warm))
print("info warm, new context per call:   ", percentiles(fresh))
with concurrent.futures.ThreadPoolExecutor(8) as executor:
    list(executor.map(lambda i: function("misbehave?do=wait" if i % 2 else "count"), range(16)))
metrics = call("/admin/metrics", headers=ADMIN)[2].decode()
print("info", ", ".join(line.removeprefix("baseveo_functions_") for line in metrics.splitlines() if line.startswith("baseveo_functions_process")))
check("metrics count calls, processes and refused connections", 'result="function_busy"' in metrics and re.search(r"refused_connections_total [1-9]", metrics), metrics[:500])
check("metrics count crashes, cold starts, waits, CPU and memory", all(re.search(pattern, metrics) for pattern in (
    r'calls_total\{function="misbehave",trigger="request",result="function_crashed"\} [1-9]', r'cold_starts_total\{function="misbehave"\} [1-9]',
    r'call_wait_seconds_count\{function="misbehave"\} [1-9]', r'cpu_seconds_total\{function="count"\} (?!0\n)\d',
    r"processes_maximum [1-9]", r"processes_memory_bytes [1-9]")), metrics)
print("info memory of the container:      ", inside("cat /sys/fs/cgroup/memory.current | awk '{print int($1/1048576)\" MiB\"}'"))

seen = recorded("scheduled", lambda one: one["finished_at"])
for _ in range(12):
    if seen:
        break
    seen = recorded("scheduled", lambda one: one["finished_at"])
check("a schedule calls its function", seen and seen["trigger"] == "schedule" and seen["status"] == "succeeded" and '"path":"/tick"' in seen["output"], seen)

# Nothing is left behind
docker("kill", "--signal", "TERM", "functions")
for _ in range(100):
    if not docker("ps", "--status", "running", "--quiet", "functions").stdout.strip():
        break
    time.sleep(0.2)
logs = docker("logs", "--no-log-prefix", "functions").stdout
check("it stops by itself, every sandbox first", docker("ps", "--all", "--format", "{{.ExitCode}}", "functions").stdout.strip() == "0" and "did not stop" not in logs, logs[-1500:])

print(f"\n{len(failures)} failed" if failures else "\nall passed")
sys.exit(bool(failures))
