# Ubuntu 23.10 and later refuse user namespaces to programs without a profile, and Docker's own
# profile refuses every mount. This is Docker's profile, with the two rights gVisor needs.
# Install it with: sudo apparmor_parser --replace apparmor.profile
abi <abi/4.0>,
#include <tunables/global>

profile baseveo-functions flags=(attach_disconnected,mediate_deleted) {
  #include <abstractions/base>

  network,
  capability,
  file,
  signal,
  umount,
  mount,
  pivot_root,
  userns,
  ptrace (trace,read,tracedby,readby) peer=baseveo-functions,

  deny @{PROC}/sys/kernel/{?,??,[^s][^h][^m]**} w,
  deny @{PROC}/sysrq-trigger rwklx,
  deny @{PROC}/kcore rwklx,
  deny /sys/firmware/** rwklx,
  deny /sys/devices/virtual/powercap/** rwklx,
  deny /sys/kernel/security/** rwklx,
}
