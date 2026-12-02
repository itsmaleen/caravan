package syncengine

import "os"

// Exported wrappers for helpers other packages (internal/wip) reuse to write
// service definitions the same way the sync daemon does. They add no
// behaviour of their own.

// XMLEscape escapes the five predefined XML entities (for launchd plists).
func XMLEscape(s string) string { return xmlEscape(s) }

// SystemdQuote renders one ExecStart argument safely.
func SystemdQuote(arg string) string { return systemdQuote(arg) }

// SystemdEscape escapes backslash, double quote and % for a unit value.
func SystemdEscape(s string) string { return systemdEscape(s) }

// WriteFileAtomic writes data beside path and renames it into place.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	return writeFileAtomic(path, data, perm)
}

// LaunchAgentsDirPath is the effective ~/Library/LaunchAgents (honours LaunchAgentsDir).
func LaunchAgentsDirPath() string { return resolvedLaunchAgentsDir() }

// SystemdUnitDirPath is the effective systemd user unit dir (honours SystemdUnitDir).
func SystemdUnitDirPath() string { return resolvedSystemdUnitDir() }

// SystemdLogDirPath is the directory the Linux daemons log to.
func SystemdLogDirPath() string { return resolvedSystemdLogDir() }

// StateDirPath is the effective sync state directory (honours StateDir).
func StateDirPath() string { return resolvedStateDir() }

// WarnIfNoLinger prints a note when the systemd user manager stops at logout.
func WarnIfNoLinger() { warnIfNoLinger() }
