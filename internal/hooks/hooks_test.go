package hooks

import (
	"strings"
	"testing"
)

func TestCommandUnset(t *testing.T) {
	t.Setenv(ReviewEnv, "")
	if cmd := Command(ReviewEnv, "td-1"); cmd != nil {
		t.Fatalf("expected nil command, got %v", cmd.Args)
	}
}

func TestCommandPassesIssueID(t *testing.T) {
	t.Setenv(ReviewEnv, "printf '%s|%s'")
	out, err := Command(ReviewEnv, "td-1 x").Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != "td-1 x|" {
		t.Fatalf("got %q", got)
	}
}
