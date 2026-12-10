package monitor

import (
	"errors"
	"sort"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/marcus/td/internal/db"
	"github.com/marcus/td/internal/models"
	"github.com/marcus/td/pkg/monitor/keymap"
)

func TestHookFailureShownOutsideForms(t *testing.T) {
	m := newTestModel()
	updated, cmd := m.Update(HookFinishedMsg{Env: "TD_REVIEW_COMMAND", Err: errors.New("exit status 1")})
	got := updated.(Model)
	if !got.StatusIsError || !strings.Contains(got.StatusMessage, "TD_REVIEW_COMMAND failed") {
		t.Fatalf("status = %q (error=%v), want TD_REVIEW_COMMAND failure", got.StatusMessage, got.StatusIsError)
	}
	if cmd == nil {
		t.Fatal("expected a refresh command after the hook")
	}
}

func TestHookRefusalReasonShown(t *testing.T) {
	const reason = "ai-ws: td-1 is missing its acceptance criteria; add them with td update td-1"
	for _, env := range []string{"TD_SEND_COMMAND", "TD_REVIEW_COMMAND", "TD_GO_COMMAND"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, `f() { echo progress; echo "`+reason+`" >&2; echo >&2; exit 1; }; f`)
			cmd, tail := hookCommand(env, "td-1")
			msg := hookFinished(env, tail, cmd.Run())

			updated, _ := newTestModel().Update(msg)
			got := updated.(Model)
			if !got.StatusIsError || got.StatusMessage != reason {
				t.Fatalf("status = %q (error=%v), want %q", got.StatusMessage, got.StatusIsError, reason)
			}

			updated, _ = got.Update(ClearStatusMsg{})
			if got = updated.(Model); got.StatusMessage != reason {
				t.Fatalf("timer cleared the refusal: status = %q", got.StatusMessage)
			}

			updated, _ = got.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
			if got = updated.(Model); got.StatusMessage != "" || got.StatusIsError {
				t.Fatalf("key press kept status %q", got.StatusMessage)
			}
		})
	}
}

func TestHookSuccessSetsNoStatus(t *testing.T) {
	t.Setenv("TD_SEND_COMMAND", "echo noise >&2; true")
	cmd, tail := hookCommand("TD_SEND_COMMAND", "td-1")
	msg := hookFinished("TD_SEND_COMMAND", tail, cmd.Run())

	updated, _ := newTestModel().Update(msg)
	if got := updated.(Model); got.StatusMessage != "" || got.StatusIsError || got.StatusSticky {
		t.Fatalf("status = %q (error=%v), want none", got.StatusMessage, got.StatusIsError)
	}
}

func TestReviewKeyInEveryIssueView(t *testing.T) {
	km := newTestKeymap()
	for _, ctx := range []keymap.Context{keymap.ContextMain, keymap.ContextModal, keymap.ContextBoard} {
		cmd, ok := km.Lookup(tea.KeyPressMsg{Code: 'd', Text: "d"}, ctx)
		if !ok || cmd != keymap.CmdReviewExternal {
			t.Errorf("d in %s = %v (found %v), want review", ctx, cmd, ok)
		}
	}
}

func TestGoKeyInEveryIssueView(t *testing.T) {
	km := newTestKeymap()
	for _, ctx := range []keymap.Context{keymap.ContextMain, keymap.ContextModal, keymap.ContextBoard} {
		cmd, ok := km.Lookup(tea.KeyPressMsg{Code: 'o', Text: "o"}, ctx)
		if !ok || cmd != keymap.CmdGoExternal {
			t.Errorf("o in %s = %v (found %v), want go", ctx, cmd, ok)
		}
	}
}

func TestSendKeyRunsHookWhenSet(t *testing.T) {
	m := newTestModel()
	m.ModalStack = []ModalEntry{{IssueID: "td-1", Issue: &models.Issue{ID: "td-1", Title: "Thing"}}}

	t.Setenv("TD_SEND_COMMAND", "")
	got, _ := m.sendToWorktree()
	if gm := got.(Model); !gm.StatusIsError || !strings.Contains(gm.StatusMessage, "TD_SEND_COMMAND") {
		t.Fatalf("unset, standalone: status = %q, want it to name TD_SEND_COMMAND", gm.StatusMessage)
	}

	m.Embedded = true
	_, cmd := m.sendToWorktree()
	if msg, ok := cmd().(SendTaskToWorktreeMsg); !ok || msg.TaskID != "td-1" {
		t.Fatalf("unset, embedded: msg = %#v, want SendTaskToWorktreeMsg for td-1", cmd())
	}
	m.Embedded = false

	t.Setenv("TD_SEND_COMMAND", "true")
	_, cmd = m.sendToWorktree()
	if cmd == nil {
		t.Fatal("set: no command")
	}
	if _, ok := cmd().(SendTaskToWorktreeMsg); ok {
		t.Fatal("set: still emitted SendTaskToWorktreeMsg instead of running the hook")
	}
}

func TestCloseHookCoversCascadedChildren(t *testing.T) {
	t.Setenv("TD_CLOSE_HOOK", "true")
	baseDir := t.TempDir()
	database, err := db.Initialize(baseDir)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = database.Close() }()

	epic := &models.Issue{Title: "epic", Type: models.TypeEpic, Status: models.StatusInReview, ImplementerSession: "ses-impl"}
	if err := database.CreateIssue(epic); err != nil {
		t.Fatalf("create epic: %v", err)
	}
	child := &models.Issue{Title: "child", Type: models.TypeTask, Status: models.StatusInReview, ImplementerSession: "ses-impl", ParentID: epic.ID}
	if err := database.CreateIssue(child); err != nil {
		t.Fatalf("create child: %v", err)
	}
	other := &models.Issue{Title: "unrelated", Type: models.TypeTask, Status: models.StatusOpen}
	if err := database.CreateIssue(other); err != nil {
		t.Fatalf("create other: %v", err)
	}

	m := newSelfReviewTestModel(database, baseDir, "ses-reviewer", epic.ID)
	open := m.openIssueIDs()
	m.approveSelectedIssue()
	got := m.closedSince(open)
	sort.Strings(got)
	want := []string{epic.ID, child.ID}
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("closed = %v, want %v (epic and its cascaded child)", got, want)
	}
}

func TestCloseHookSkipsListingWhenUnset(t *testing.T) {
	t.Setenv("TD_CLOSE_HOOK", "")
	database, err := db.Initialize(t.TempDir())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.CreateIssue(&models.Issue{Title: "x", Type: models.TypeTask, Status: models.StatusOpen}); err != nil {
		t.Fatal(err)
	}
	if ids := (Model{DB: database}).openIssueIDs(); ids != nil {
		t.Fatalf("openIssueIDs = %v with TD_CLOSE_HOOK unset, want nil", ids)
	}
}
