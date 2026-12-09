package monitor

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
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
