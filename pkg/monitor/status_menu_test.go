package monitor

import (
	"reflect"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/marcus/td/internal/db"
	"github.com/marcus/td/internal/models"
	"github.com/marcus/td/pkg/monitor/keymap"
)

func menuActions(items []statusMenuItem) []statusMenuAction {
	out := make([]statusMenuAction, len(items))
	for i, it := range items {
		out[i] = it.Action
	}
	return out
}

func TestStatusMenuItems(t *testing.T) {
	tests := []struct {
		name       string
		status     models.Status
		labels     []string
		canApprove bool
		want       []statusMenuAction
	}{
		{"open", models.StatusOpen, nil, true,
			[]statusMenuAction{statusMenuStart, statusMenuBlock, statusMenuReview, statusMenuClose, statusMenuHold}},
		{"open on hold", models.StatusOpen, []string{"Hold"}, true,
			[]statusMenuAction{statusMenuStart, statusMenuBlock, statusMenuReview, statusMenuClose, statusMenuUnhold}},
		{"in progress", models.StatusInProgress, nil, true,
			[]statusMenuAction{statusMenuStop, statusMenuBlock, statusMenuReview, statusMenuClose, statusMenuHold}},
		{"blocked", models.StatusBlocked, nil, true,
			[]statusMenuAction{statusMenuUnblock, statusMenuClose, statusMenuHold}},
		{"in review from task list", models.StatusInReview, nil, true,
			[]statusMenuAction{statusMenuApprove, statusMenuHold}},
		{"in review elsewhere", models.StatusInReview, nil, false,
			[]statusMenuAction{statusMenuHold}},
		{"closed", models.StatusClosed, []string{"hold"}, true,
			[]statusMenuAction{statusMenuReopen}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := menuActions(statusMenuItems(&models.Issue{Status: tt.status, Labels: tt.labels}, tt.canApprove))
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStatusMenuBoundToM(t *testing.T) {
	km := newTestKeymap()
	for _, ctx := range []keymap.Context{keymap.ContextMain, keymap.ContextBoard, keymap.ContextModal, keymap.ContextEpicTasks} {
		cmd, ok := km.Lookup(tea.KeyPressMsg{Code: 'm', Text: "m"}, ctx)
		if !ok || cmd != keymap.CmdChangeStatus {
			t.Errorf("%s: m maps to %v (found=%v), want CmdChangeStatus", ctx, cmd, ok)
		}
	}
}

func newStatusMenuModel(t *testing.T, status models.Status, holder string) (Model, *db.DB, string) {
	t.Helper()
	baseDir := t.TempDir()
	database, err := db.Initialize(baseDir)
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	issue := newHeldIssue(t, database, "Menu target", status, holder)
	m := newTestModel()
	m.DB = database
	m.BaseDir = baseDir
	m.Cursor[PanelTaskList] = 0
	m.SelectedID[PanelTaskList] = issue.ID
	m.TaskListRows = []TaskListRow{{Issue: *issue, Category: CategoryReady}}
	return m, database, issue.ID
}

func press(t *testing.T, m Model, key string) Model {
	t.Helper()
	msg := tea.KeyPressMsg{Code: rune(key[0]), Text: key}
	switch key {
	case "enter":
		msg = tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		msg = tea.KeyPressMsg{Code: tea.KeyEsc}
	}
	updated, _ := m.handleKey(msg)
	return updated.(Model)
}

// pick opens the menu and chooses the item with the given action.
func pick(t *testing.T, m Model, action statusMenuAction) Model {
	t.Helper()
	m = press(t, m, "m")
	if m.StatusMenu == nil {
		t.Fatal("m did not open the status menu")
	}
	for i, it := range m.StatusMenu.Items {
		if it.Action == action {
			for range i {
				m = press(t, m, "j")
			}
			m = press(t, m, "enter")
			if m.StatusMenu != nil {
				t.Fatal("menu still open after picking")
			}
			if m.StatusIsError {
				t.Fatalf("%s reported an error: %s", action, m.StatusMessage)
			}
			return m
		}
	}
	t.Fatalf("menu has no %s item: %v", action, menuActions(m.StatusMenu.Items))
	return m
}

func issueNow(t *testing.T, database *db.DB, id string) *models.Issue {
	t.Helper()
	got, err := database.GetIssue(id)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	return got
}

func TestStatusMenuStartBlockUnblock(t *testing.T) {
	m, database, id := newStatusMenuModel(t, models.StatusOpen, "")

	m = pick(t, m, statusMenuStart)
	got := issueNow(t, database, id)
	if got.Status != models.StatusInProgress || got.ImplementerSession != m.SessionID {
		t.Fatalf("after start: status=%s implementer=%q", got.Status, got.ImplementerSession)
	}

	m.TaskListRows[0].Issue = *got
	m = pick(t, m, statusMenuBlock)
	if s := issueNow(t, database, id).Status; s != models.StatusBlocked {
		t.Fatalf("after block: status=%s", s)
	}

	m = pick(t, m, statusMenuUnblock)
	if s := issueNow(t, database, id).Status; s != models.StatusOpen {
		t.Fatalf("after unblock: status=%s", s)
	}
}

func TestStatusMenuStopReleasesClaim(t *testing.T) {
	m, database, id := newStatusMenuModel(t, models.StatusInProgress, "ses_agent")
	pick(t, m, statusMenuStop)
	assertOpenAndUnclaimed(t, database, id)
}

func TestStatusMenuHoldToggle(t *testing.T) {
	m, database, id := newStatusMenuModel(t, models.StatusOpen, "")

	m = pick(t, m, statusMenuHold)
	if !hasLabel(issueNow(t, database, id).Labels, HoldLabel) {
		t.Fatal("hold label not added")
	}
	m = pick(t, m, statusMenuUnhold)
	if hasLabel(issueNow(t, database, id).Labels, HoldLabel) {
		t.Fatal("hold label not removed")
	}
}

func TestStatusMenuDigitAndEscape(t *testing.T) {
	m, database, id := newStatusMenuModel(t, models.StatusOpen, "")

	m = press(t, m, "m")
	m = press(t, m, "esc")
	if m.StatusMenu != nil {
		t.Fatal("esc did not close the menu")
	}
	if s := issueNow(t, database, id).Status; s != models.StatusOpen {
		t.Fatalf("esc changed status to %s", s)
	}

	m = press(t, m, "m")
	m = press(t, m, "2") // Block
	if s := issueNow(t, database, id).Status; s != models.StatusBlocked {
		t.Fatalf("digit 2: status=%s, want blocked", s)
	}
}
