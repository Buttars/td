package cmd

import (
	"fmt"
	"strings"

	"github.com/marcus/td/internal/db"
	"github.com/marcus/td/internal/input"
	"github.com/marcus/td/internal/models"
	"github.com/spf13/cobra"
)

// Verification records ride in the existing done/uncertain columns rather
// than new ones: a local schema migration would collide with upstream's
// numbering, and these columns already sync.
const (
	verifiedPrefix   = "verified: "
	unverifiedPrefix = "unverified: "
)

func registerVerificationFlags(cmd *cobra.Command) {
	cmd.Flags().StringArray("verified", nil, "Check that ran: '<cmd> → <result>' (repeatable)")
	cmd.Flags().StringArray("unverified", nil, "Check that did not run: '<check> (why)' (repeatable)")
}

func verificationFlagsSet(cmd *cobra.Command) bool {
	verified, _ := cmd.Flags().GetStringArray("verified")
	unverified, _ := cmd.Flags().GetStringArray("unverified")
	return len(verified) > 0 || len(unverified) > 0
}

func addVerificationFromFlags(cmd *cobra.Command, h *models.Handoff, stdinUsed bool) bool {
	verified, _ := cmd.Flags().GetStringArray("verified")
	unverified, _ := cmd.Flags().GetStringArray("unverified")
	var v, u []string
	v, stdinUsed = input.ExpandFlagValues(verified, stdinUsed)
	u, stdinUsed = input.ExpandFlagValues(unverified, stdinUsed)
	for _, item := range v {
		h.Done = append(h.Done, verifiedPrefix+item)
	}
	for _, item := range u {
		h.Uncertain = append(h.Uncertain, unverifiedPrefix+item)
	}
	return stdinUsed
}

func hasVerification(h *models.Handoff) bool {
	if h == nil {
		return false
	}
	for _, item := range h.Done {
		if strings.HasPrefix(item, verifiedPrefix) {
			return true
		}
	}
	for _, item := range h.Uncertain {
		if strings.HasPrefix(item, unverifiedPrefix) {
			return true
		}
	}
	return false
}

// checkVerificationGate returns an error when issueID cannot enter review
// because its latest handoff records no verification.
func checkVerificationGate(database *db.DB, issueID string) error {
	handoff, err := database.GetLatestHandoff(issueID)
	if err != nil {
		return fmt.Errorf("%s: read handoff: %w", issueID, err)
	}
	if handoff == nil {
		return fmt.Errorf("%s: no handoff with a --verified or --unverified record; run `td handoff %s --verified '<cmd> → <result>'` or `--unverified '<check> (why)'`", issueID, issueID)
	}
	if !hasVerification(handoff) {
		return fmt.Errorf("%s: latest handoff has no --verified or --unverified record; run `td handoff %s --verified '<cmd> → <result>'` or `--unverified '<check> (why)'`", issueID, issueID)
	}
	return nil
}
