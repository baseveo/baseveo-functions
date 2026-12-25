#!/usr/bin/env python3
"""Writes seccomp.json: Docker's default profile, plus what gVisor needs to build a sandbox.

    python3 seccomp.py default.json > seccomp.json

default.json is https://github.com/moby/profiles/blob/main/seccomp/default.json. Docker already
allows these calls, but only to a container with CAP_SYS_ADMIN. Without it, they only work inside
the user namespace that gVisor creates for itself.
"""
import json
import sys

NEEDED = ["chroot", "clone", "clone3", "mount", "mount_setattr", "pivot_root", "umount2"]

profile = json.load(open(sys.argv[1]))
kept = []
for rule in profile["syscalls"]:
    # The default refuses clone3 (which starts a process in its cgroup) and the clone of namespaces:
    if rule["names"] in (["clone"], ["clone3"]):
        continue
    kept.append(rule)
kept.append({"names": NEEDED, "action": "SCMP_ACT_ALLOW"})
profile["syscalls"] = kept
json.dump(profile, sys.stdout, indent=1)
print()
