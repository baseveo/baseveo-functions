# Ubuntu 23.10 and later refuse user namespaces to programs without a profile, and Docker's own
# profile refuses every mount. This is Docker's profile (github.com/moby/profiles, apparmor), with the
# rights gVisor needs: mount, pivot_root and userns.
# Install it with: sudo apparmor_parser --replace apparmor.profile
abi <abi/4.0>,
#include <tunables/global>

profile baseveo-functions flags=(attach_disconnected,mediate_deleted) {
  #include <abstractions/base>

  network,
  # Kinds of sockets that the kernel no longer has, its crypto API (alg) and the host's (vsock).
  deny network ax25,
  deny network ipx,
  deny network appletalk,
  deny network netrom,
  deny network rose,
  deny network econet,
  deny network atmsvc,
  deny network irda,
  deny network wanpipe,
  deny network isdn,
  deny network caif,
  deny network alg,
  deny network vsock,
  capability,
  file,
  umount,
  mount,
  pivot_root,
  userns,

  # Signals come from Docker or stay in the container. The second name is the one the kernel gives
  # to a process of this profile that changes its own.
  signal (receive) peer=unconfined,
  signal (receive) peer=runc,
  signal (receive) peer=crun,
  signal (receive) peer=dockerd,
  signal (send,receive) peer=baseveo-functions,
  signal (send,receive) peer=baseveo-functions//&unconfined,
  ptrace (trace,read,tracedby,readby) peer=baseveo-functions,
  ptrace (trace,read,tracedby,readby) peer=baseveo-functions//&unconfined,

  # Of /proc, only the folders of processes and kernel/shm* can be written; of /sys, only cgroups.
  # gVisor prepares the root of a sandbox in a tmpfs that it mounts on /proc/fs: Docker makes the real
  # one read-only.
  deny @{PROC}/* w,
  deny @{PROC}/{[^1-9/],[^1-9f/][^0-9/],f[^0-9s/],[^1-9s/][^0-9y/][^0-9s/],[^1-9/][^0-9/][^0-9/][^0-9/]*}/** w,
  deny @{PROC}/sys/[^k]** w,
  deny @{PROC}/sys/kernel/{?,??,[^s][^h][^m]**} w,
  deny @{PROC}/sysrq-trigger rwklx,
  deny @{PROC}/kcore rwklx,
  deny /sys/[^f]*/** wklx,
  deny /sys/f[^s]*/** wklx,
  deny /sys/fs/[^c]*/** wklx,
  deny /sys/fs/c[^g]*/** wklx,
  deny /sys/fs/cg[^r]*/** wklx,
  deny /sys/firmware/** rwklx,
  deny /sys/devices/virtual/powercap/** rwklx,
  deny /sys/kernel/security/** rwklx,
}
