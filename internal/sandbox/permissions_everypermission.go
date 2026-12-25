//go:build everypermission

package sandbox

// permissions of the build that tests/check.py uses to try the sandbox alone, without the barrier
// of Deno. No published image has it.
func permissions() []string { return []string{"--allow-all"} }
