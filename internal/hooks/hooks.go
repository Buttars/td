// Package hooks runs user-configured shell commands at points in the issue
// lifecycle. Each hook is a shell command read from an environment variable
// and called with the issue ID as its only argument.
package hooks

import (
	"os"
	"os/exec"
	"strings"
)

const (
	// ReviewEnv names the command the monitor's review key runs.
	ReviewEnv = "TD_REVIEW_COMMAND"
	// GoEnv names the command the monitor's go key runs.
	GoEnv = "TD_GO_COMMAND"
	// CloseEnv names the command run after an issue is closed.
	CloseEnv = "TD_CLOSE_HOOK"
	// SendEnv names the command the monitor's send-to-worktree key runs.
	SendEnv = "TD_SEND_COMMAND"
)

// Command builds the hook command for issueID, or returns nil when the
// environment variable is unset.
func Command(env, issueID string) *exec.Cmd {
	command := strings.TrimSpace(os.Getenv(env))
	if command == "" {
		return nil
	}
	return exec.Command("sh", "-c", command+` "$1"`, "sh", issueID)
}
