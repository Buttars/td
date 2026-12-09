package cmd

import (
	"fmt"
	"os"

	"github.com/marcus/td/internal/db"
	"github.com/marcus/td/internal/hooks"
	"github.com/marcus/td/internal/models"
	"github.com/spf13/cobra"
)

func init() {
	for _, c := range []*cobra.Command{approveCmd, closeCmd} {
		c.RunE = withCloseHook(c.RunE)
	}
}

// withCloseHook runs TD_CLOSE_HOOK for every issue the command closed,
// including cascaded children, after the command itself has finished.
func withCloseHook(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		if hooks.Command(hooks.CloseEnv, "") == nil {
			return run(cmd, args)
		}
		baseDir := getBaseDir()
		open := listIssueIDs(baseDir, db.ListIssuesOptions{Status: []models.Status{
			models.StatusOpen, models.StatusInProgress, models.StatusBlocked, models.StatusInReview,
		}})
		err := run(cmd, args)
		if len(open) == 0 {
			return err
		}
		for _, id := range listIssueIDs(baseDir, db.ListIssuesOptions{IDs: open, Status: []models.Status{models.StatusClosed}}) {
			hook := hooks.Command(hooks.CloseEnv, id)
			hook.Stdin = os.Stdin
			// Stdout goes to stderr so --json output stays parseable.
			hook.Stdout = os.Stderr
			hook.Stderr = os.Stderr
			if hookErr := hook.Run(); hookErr != nil {
				fmt.Fprintf(os.Stderr, "%s failed for %s: %v\n", hooks.CloseEnv, id, hookErr)
			}
		}
		return err
	}
}

func listIssueIDs(baseDir string, opts db.ListIssuesOptions) []string {
	database, err := db.Open(baseDir)
	if err != nil {
		return nil
	}
	defer func() { _ = database.Close() }()
	issues, err := database.ListIssues(opts)
	if err != nil {
		return nil
	}
	ids := make([]string, len(issues))
	for i, issue := range issues {
		ids[i] = issue.ID
	}
	return ids
}
