package cmd

import (
	"strings"
	"testing"

	"github.com/marcus/td/internal/db"
	"github.com/marcus/td/internal/models"
	"github.com/spf13/cobra"
)

type scopedCommandCase struct {
	cmd     *cobra.Command
	setup   func(t *testing.T, database *db.DB, issue *models.Issue)
	applied func(t *testing.T, database *db.DB, id string) bool
}

func statusIs(want models.Status) func(*testing.T, *db.DB, string) bool {
	return func(t *testing.T, database *db.DB, id string) bool {
		t.Helper()
		got, err := database.GetIssue(id)
		if err != nil {
			t.Fatal(err)
		}
		return got.Status == want
	}
}

func hasHandoff(t *testing.T, database *db.DB, id string) bool {
	t.Helper()
	h, err := database.GetLatestHandoff(id)
	if err != nil {
		t.Fatal(err)
	}
	return h != nil
}

func scopedCommandCases() map[string]scopedCommandCase {
	inProgress := func(t *testing.T, database *db.DB, issue *models.Issue) {
		issue.Status = models.StatusInProgress
	}
	return map[string]scopedCommandCase{
		"start":   {startCmd, nil, statusIs(models.StatusInProgress)},
		"block":   {blockCmd, nil, statusIs(models.StatusBlocked)},
		"review":  {reviewCmd, inProgress, statusIs(models.StatusInReview)},
		"handoff": {handoffCmd, inProgress, hasHandoff},
	}
}

func scopeTestIssue(t *testing.T, database *db.DB, c scopedCommandCase, title string) *models.Issue {
	t.Helper()
	issue := &models.Issue{Title: title, Status: models.StatusOpen}
	if c.setup != nil {
		c.setup(t, database, issue)
	}
	if err := database.CreateIssue(issue); err != nil {
		t.Fatal(err)
	}
	if c.cmd == reviewCmd {
		if err := database.AddHandoff(&models.Handoff{
			IssueID:   issue.ID,
			SessionID: "ses_verification_test",
			Done:      []string{verifiedPrefix + "go test → ok"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return issue
}

func runScoped(t *testing.T, c *cobra.Command, args ...string) (error, string) {
	t.Helper()
	if c == handoffCmd {
		for _, name := range []string{"done", "remaining", "decision", "uncertain", "verified", "unverified"} {
			resetSliceFlag(t, handoffCmd, name)
		}
	}
	if c == reviewCmd {
		_ = reviewCmd.Flags().Set("minor", "false")
	}
	var runErr error
	_, stderr := captureStdoutStderr(t, func() {
		if c.Args != nil {
			if runErr = c.Args(c, args); runErr != nil {
				return
			}
		}
		runErr = c.RunE(c, args)
	})
	return runErr, stderr
}

func TestTaskScopeRefusesForeignID(t *testing.T) {
	for name, c := range scopedCommandCases() {
		t.Run(name, func(t *testing.T) {
			database := verificationTestDB(t)
			own := scopeTestIssue(t, database, c, "own")
			foreign := scopeTestIssue(t, database, c, "foreign")
			t.Setenv("TD_TASK", own.ID)

			err, stderr := runScoped(t, c.cmd, foreign.ID)
			if err == nil {
				t.Fatalf("%s %s succeeded with TD_TASK=%s", name, foreign.ID, own.ID)
			}
			if !strings.Contains(stderr, "td comment "+foreign.ID) {
				t.Errorf("error does not point to td comment: %q", stderr)
			}
			if c.applied(t, database, foreign.ID) {
				t.Errorf("%s changed %s despite refusal", name, foreign.ID)
			}
		})
	}
}

func TestTaskScopeAllowsAnyIDWhenUnset(t *testing.T) {
	for name, c := range scopedCommandCases() {
		t.Run(name, func(t *testing.T) {
			database := verificationTestDB(t)
			issue := scopeTestIssue(t, database, c, "any")
			t.Setenv("TD_TASK", "")

			if err, stderr := runScoped(t, c.cmd, issue.ID); err != nil {
				t.Fatalf("%s failed with TD_TASK unset: %v\n%s", name, err, stderr)
			}
			if !c.applied(t, database, issue.ID) {
				t.Errorf("%s did not apply to %s", name, issue.ID)
			}
		})
	}
}

func TestTaskScopeDefaultsToTask(t *testing.T) {
	for name, c := range scopedCommandCases() {
		t.Run(name, func(t *testing.T) {
			database := verificationTestDB(t)
			issue := scopeTestIssue(t, database, c, "own")
			t.Setenv("TD_TASK", issue.ID)

			if err, stderr := runScoped(t, c.cmd); err != nil {
				t.Fatalf("bare %s failed: %v\n%s", name, err, stderr)
			}
			if !c.applied(t, database, issue.ID) {
				t.Errorf("bare %s did not apply to TD_TASK %s", name, issue.ID)
			}
		})
	}
}

func TestTaskScopeHandoffMessageOnlyUsesTask(t *testing.T) {
	database := verificationTestDB(t)
	issue := &models.Issue{Title: "own", Status: models.StatusInProgress}
	if err := database.CreateIssue(issue); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TD_TASK", strings.TrimPrefix(issue.ID, "td-"))

	if err, stderr := runScoped(t, handoffCmd, "wrapped up"); err != nil {
		t.Fatalf("handoff with message only failed: %v\n%s", err, stderr)
	}
	h, err := database.GetLatestHandoff(issue.ID)
	if err != nil || h == nil || len(h.Done) == 0 || h.Done[0] != "wrapped up" {
		t.Fatalf("handoff not recorded on TD_TASK with the message: %+v, %v", h, err)
	}
}

func TestTaskScopeLeavesCommentAndCreateOpen(t *testing.T) {
	database := verificationTestDB(t)
	own := &models.Issue{Title: "own"}
	foreign := &models.Issue{Title: "foreign"}
	for _, issue := range []*models.Issue{own, foreign} {
		if err := database.CreateIssue(issue); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TD_TASK", own.ID)

	if err, stderr := runScoped(t, commentCmd, foreign.ID, "note for another task"); err != nil {
		t.Fatalf("comment on a foreign task refused: %v\n%s", err, stderr)
	}
	if err, stderr := runScoped(t, createCmd, "new work found along the way"); err != nil {
		t.Fatalf("create refused: %v\n%s", err, stderr)
	}
}

func TestTaskScopeRefusesApproveAndClose(t *testing.T) {
	for _, c := range []*cobra.Command{approveCmd, closeCmd} {
		t.Run(c.Name(), func(t *testing.T) {
			database := verificationTestDB(t)
			own := &models.Issue{Title: "own", Status: models.StatusInReview, Minor: true}
			if err := database.CreateIssue(own); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TD_TASK", own.ID)

			err, stderr := runScoped(t, c, own.ID)
			if err == nil {
				t.Fatalf("%s %s succeeded with TD_TASK set", c.Name(), own.ID)
			}
			if !strings.Contains(stderr, "td review "+own.ID) {
				t.Errorf("error does not point to td review: %q", stderr)
			}
			if statusIs(models.StatusClosed)(t, database, own.ID) {
				t.Errorf("%s closed %s despite refusal", c.Name(), own.ID)
			}
		})
	}
}

func TestTaskScopeAllowsCloseWhenUnset(t *testing.T) {
	database := verificationTestDB(t)
	issue := &models.Issue{Title: "minor", Status: models.StatusOpen, Minor: true}
	if err := database.CreateIssue(issue); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TD_TASK", "")

	if err, stderr := runScoped(t, closeCmd, issue.ID); err != nil {
		t.Fatalf("close failed with TD_TASK unset: %v\n%s", err, stderr)
	}
	if !statusIs(models.StatusClosed)(t, database, issue.ID) {
		t.Error("close did not apply")
	}
}
