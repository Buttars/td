package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/marcus/td/internal/db"
	"github.com/marcus/td/internal/output"
	"github.com/spf13/cobra"
)

// TD_TASK pins an agent to one task: guarded commands refuse any other ID
// and default to it when none is given. comment and create stay open so the
// agent can still note things on other tasks or file new ones.
const taskScopeEnv = "TD_TASK"

func scopedTask() string {
	task := strings.TrimSpace(os.Getenv(taskScopeEnv))
	if task == "" {
		return ""
	}
	return db.NormalizeIssueID(task)
}

func foreignTaskError(cmdName, id, task string) error {
	return fmt.Errorf("%s %s refused: %s=%s limits this session to that task; use `td comment %s \"...\"` to note something on it, or `td create` for new work",
		cmdName, id, taskScopeEnv, task, id)
}

func scopeIDsToTask(cmdName string, args []string) ([]string, error) {
	task := scopedTask()
	if task == "" {
		return args, nil
	}
	if len(args) == 0 {
		return []string{task}, nil
	}
	for _, id := range args {
		if db.NormalizeIssueID(id) != task {
			return nil, foreignTaskError(cmdName, id, task)
		}
	}
	return args, nil
}

// handoff takes [issue-id] [message], and a lone argument that is not an ID
// is the message.
func scopeHandoffToTask(args []string) ([]string, error) {
	task := scopedTask()
	if task == "" {
		return args, nil
	}
	switch {
	case len(args) == 0:
		return []string{task}, nil
	case len(args) == 1 && !issueIDPattern.MatchString(args[0]):
		return []string{task, args[0]}, nil
	}
	if db.NormalizeIssueID(args[0]) != task {
		return nil, foreignTaskError("handoff", args[0], task)
	}
	return args, nil
}

func guardTaskScope(c *cobra.Command, scope func([]string) ([]string, error)) {
	origArgs, origRun := c.Args, c.RunE
	c.Args = func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 && scopedTask() != "" {
			return nil
		}
		if origArgs == nil {
			return nil
		}
		return origArgs(cmd, args)
	}
	c.RunE = func(cmd *cobra.Command, args []string) error {
		scoped, err := scope(args)
		if err != nil {
			cmd.SilenceUsage = true
			return reportFailure(jsonMode(cmd), output.ErrCodeInvalidInput, err)
		}
		return origRun(cmd, scoped)
	}
}

// Package-level command vars are initialized before any init runs, so every
// RunE wrapped here is already set.
func init() {
	for _, c := range []*cobra.Command{startCmd, reviewCmd, blockCmd} {
		name := c.Name()
		guardTaskScope(c, func(args []string) ([]string, error) { return scopeIDsToTask(name, args) })
	}
	guardTaskScope(handoffCmd, scopeHandoffToTask)
	refuseUnderTaskScope(approveCmd)
	refuseUnderTaskScope(closeCmd)
}

// refuseUnderTaskScope keeps an agent from closing work at all: approval is
// the reviewer's, and closing fires TD_CLOSE_HOOK, which lands the bookmark.
func refuseUnderTaskScope(c *cobra.Command) {
	origRun := c.RunE
	c.RunE = func(cmd *cobra.Command, args []string) error {
		if task := scopedTask(); task != "" {
			cmd.SilenceUsage = true
			return reportFailure(jsonMode(cmd), output.ErrCodeInvalidInput,
				fmt.Errorf("%s refused: %s=%s marks an agent session, and only a reviewer closes tasks; hand the work over with `td review %s`",
					cmd.Name(), taskScopeEnv, task, task))
		}
		return origRun(cmd, args)
	}
}
