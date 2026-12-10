package cmd

import (
	"strings"
	"testing"

	"github.com/marcus/td/internal/db"
	"github.com/marcus/td/internal/models"
	"github.com/marcus/td/internal/output"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func resetSliceFlag(t *testing.T, cmd *cobra.Command, name string) {
	t.Helper()
	f := cmd.Flags().Lookup(name)
	if err := f.Value.(pflag.SliceValue).Replace([]string{}); err != nil {
		t.Fatalf("reset %s: %v", name, err)
	}
	f.Changed = false
	t.Cleanup(func() {
		_ = f.Value.(pflag.SliceValue).Replace([]string{})
		f.Changed = false
	})
}

func verificationTestDB(t *testing.T) *db.DB {
	t.Helper()
	saveAndRestoreGlobals(t)
	t.Setenv("TD_SESSION_ID", "ses_verification_test")
	dir := t.TempDir()
	baseDirOverride = &dir
	database, err := db.Initialize(dir)
	if err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func TestHandoffVerificationFlags(t *testing.T) {
	database := verificationTestDB(t)
	issue := &models.Issue{Title: "verify", Status: models.StatusInProgress}
	if err := database.CreateIssue(issue); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"done", "remaining", "decision", "uncertain", "verified", "unverified"} {
		resetSliceFlag(t, handoffCmd, name)
	}
	for _, kv := range [][2]string{
		{"verified", "go test ./cmd → ok"},
		{"verified", "go vet ./cmd → clean"},
		{"unverified", "nix build (slow)"},
	} {
		if err := handoffCmd.Flags().Set(kv[0], kv[1]); err != nil {
			t.Fatal(err)
		}
	}

	captureStdout(t, func() {
		if err := handoffCmd.RunE(handoffCmd, []string{issue.ID}); err != nil {
			t.Fatalf("handoff failed: %v", err)
		}
	})

	h, err := database.GetLatestHandoff(issue.ID)
	if err != nil || h == nil {
		t.Fatalf("no handoff: %v", err)
	}
	shown := output.FormatIssueLong(issue, nil, h)
	for _, want := range []string{
		"verified: go test ./cmd → ok",
		"verified: go vet ./cmd → clean",
		"unverified: nix build (slow)",
	} {
		if !strings.Contains(shown, want) {
			t.Errorf("td show output missing %q:\n%s", want, shown)
		}
	}
	if !hasVerification(h) {
		t.Error("hasVerification = false for a handoff with records")
	}
}

func TestReviewVerificationGate(t *testing.T) {
	cases := []struct {
		name    string
		minor   bool
		handoff *models.Handoff
		accept  bool
		wantMsg string
	}{
		{"no handoff", false, nil, false, "no handoff with a --verified or --unverified record"},
		{"handoff without record", false, &models.Handoff{Done: []string{"did it"}}, false, "latest handoff has no --verified or --unverified record"},
		{"verified", false, &models.Handoff{Done: []string{verifiedPrefix + "go test → ok"}}, true, ""},
		{"unverified", false, &models.Handoff{Uncertain: []string{unverifiedPrefix + "e2e (no browser)"}}, true, ""},
		{"minor no handoff", true, nil, false, "no handoff with a --verified or --unverified record"},
		{"minor handoff without record", true, &models.Handoff{Done: []string{"did it"}}, false, "latest handoff has no --verified or --unverified record"},
		{"minor verified", true, &models.Handoff{Done: []string{verifiedPrefix + "go test → ok"}}, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			database := verificationTestDB(t)
			issue := &models.Issue{Title: tc.name, Status: models.StatusInProgress}
			if err := database.CreateIssue(issue); err != nil {
				t.Fatal(err)
			}
			if tc.handoff != nil {
				tc.handoff.IssueID = issue.ID
				tc.handoff.SessionID = "ses_verification_test"
				if err := database.AddHandoff(tc.handoff); err != nil {
					t.Fatal(err)
				}
			}
			_ = reviewCmd.Flags().Set("json", "false")
			_ = reviewCmd.Flags().Set("minor", map[bool]string{true: "true", false: "false"}[tc.minor])
			t.Cleanup(func() { _ = reviewCmd.Flags().Set("minor", "false") })

			var runErr error
			stdout, stderr := captureStdoutStderr(t, func() {
				runErr = reviewCmd.RunE(reviewCmd, []string{issue.ID})
			})

			got, err := database.GetIssue(issue.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.accept {
				if runErr != nil {
					t.Fatalf("review refused: %v\n%s%s", runErr, stdout, stderr)
				}
				if got.Status == models.StatusInProgress {
					t.Errorf("status still in_progress after accepted review")
				}
				return
			}
			if runErr == nil {
				t.Fatal("review succeeded without a verification record")
			}
			if got.Status != models.StatusInProgress {
				t.Errorf("status = %s, want in_progress", got.Status)
			}
			if !strings.Contains(stderr, tc.wantMsg) || !strings.Contains(stderr, issue.ID) {
				t.Errorf("stderr %q does not name %s and %q", stderr, issue.ID, tc.wantMsg)
			}
		})
	}
}
