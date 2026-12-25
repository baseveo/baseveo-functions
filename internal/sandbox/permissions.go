//go:build !everypermission

package sandbox

// permissions are those of Deno, the second barrier. The environment is only what this package puts
// there: reading a variable that is not set gives undefined, as packages expect, and not an error.
func permissions() []string {
	return []string{
		"--allow-net", "--allow-read=/run/call/in.sock,/platform,/function,/tmp", "--allow-write=/run/call/in.sock,/tmp", "--allow-env",
		// Packages ask for these at start-up. They describe the sandbox, not the host.
		"--allow-sys=hostname,osRelease,osUptime,cpus,systemMemoryInfo,homedir,uid,gid,username",
	}
}
