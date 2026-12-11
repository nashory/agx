package agent

import "runtime"

// SandboxDisableArgs returns legacy OS-specific flags that remain supported.
// The current Meta launcher ignores the old macOS/Linux disable flags, so those
// platforms use LauncherUnsandboxArgs instead.
func SandboxDisableArgs() []string {
	switch runtime.GOOS {
	case "windows":
		return []string{"--dangerously-disable-win-sandbox"}
	default:
		return nil
	}
}

// LauncherUnsandboxArgs disables the Meta launcher's sandbox while enabling
// unrestricted internet access. The launcher documents this as its supported
// no-sandbox mode on macOS and Linux.
func LauncherUnsandboxArgs() []string {
	switch runtime.GOOS {
	case "darwin", "linux":
		return []string{
			"--dangerously-enable-internet-mode",
			"--meta-add-writable-dir", "/",
		}
	default:
		return nil
	}
}
