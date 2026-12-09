package monitor

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/marcus/td/internal/db"
	"github.com/marcus/td/internal/models"
	"github.com/marcus/td/internal/workflow"
	"github.com/marcus/td/pkg/monitor/modal"
	"github.com/marcus/td/pkg/monitor/mouse"
)

// HoldLabel parks an open issue so agent pickup leaves it alone.
const HoldLabel = "hold"

type statusMenuAction string

const (
	statusMenuStart   statusMenuAction = "start"
	statusMenuStop    statusMenuAction = "stop"
	statusMenuBlock   statusMenuAction = "block"
	statusMenuUnblock statusMenuAction = "unblock"
	statusMenuReview  statusMenuAction = "review"
	statusMenuApprove statusMenuAction = "approve"
	statusMenuClose   statusMenuAction = "close"
	statusMenuReopen  statusMenuAction = "reopen"
	statusMenuHold    statusMenuAction = "hold"
	statusMenuUnhold  statusMenuAction = "unhold"
)

type statusMenuItem struct {
	Action statusMenuAction
	Label  string
}

// statusMenu is held by pointer so the modal's list section, which keeps a
// pointer to the cursor, sees moves made on later copies of the Model.
type statusMenu struct {
	IssueID string
	Title   string
	Items   []statusMenuItem
	Cursor  int
	Modal   *modal.Modal
	Mouse   *mouse.Handler
}

// statusMenuItems lists the moves open to an issue in its current status.
// canApprove is false when the approve action could not target this issue
// (it only acts on the task list selection).
func statusMenuItems(issue *models.Issue, canApprove bool) []statusMenuItem {
	var items []statusMenuItem
	add := func(a statusMenuAction, label string) {
		items = append(items, statusMenuItem{Action: a, Label: label})
	}
	switch issue.Status {
	case models.StatusOpen:
		add(statusMenuStart, "Start")
		add(statusMenuBlock, "Block")
		add(statusMenuReview, "Submit for review")
		add(statusMenuClose, "Close")
	case models.StatusInProgress:
		add(statusMenuStop, "Stop (back to open)")
		add(statusMenuBlock, "Block")
		add(statusMenuReview, "Submit for review")
		add(statusMenuClose, "Close")
	case models.StatusBlocked:
		add(statusMenuUnblock, "Unblock")
		add(statusMenuClose, "Close")
	case models.StatusInReview:
		if canApprove {
			add(statusMenuApprove, "Approve")
		}
	case models.StatusClosed:
		add(statusMenuReopen, "Reopen")
	}
	if issue.Status != models.StatusClosed {
		if hasLabel(issue.Labels, HoldLabel) {
			add(statusMenuUnhold, "Release hold")
		} else {
			add(statusMenuHold, "Put on hold")
		}
	}
	return items
}

func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if strings.EqualFold(l, want) {
			return true
		}
	}
	return false
}

// statusMenuTarget resolves the issue the menu acts on the same way
// markForReview, confirmClose and reopenIssue do, so delegating to them
// after the menu closes hits the same issue.
func (m Model) statusMenuTarget() *models.Issue {
	if md := m.CurrentModal(); md != nil && md.Issue != nil {
		if md.TaskSectionFocused && len(md.EpicTasks) > 0 && md.EpicTasksCursor < len(md.EpicTasks) {
			issue, err := m.DB.GetIssue(md.EpicTasks[md.EpicTasksCursor].ID)
			if err != nil {
				return nil
			}
			return issue
		}
		return md.Issue
	}
	if m.ActivePanel != PanelCurrentWork && m.ActivePanel != PanelTaskList {
		return nil
	}
	id := m.SelectedIssueID(m.ActivePanel)
	if id == "" {
		return nil
	}
	issue, err := m.DB.GetIssue(id)
	if err != nil {
		return nil
	}
	return issue
}

func (m Model) openStatusMenu() (tea.Model, tea.Cmd) {
	issue := m.statusMenuTarget()
	if issue == nil {
		return m, nil
	}
	canApprove := !m.ModalOpen() && m.ActivePanel == PanelTaskList
	items := statusMenuItems(issue, canApprove)
	if len(items) == 0 {
		return m, nil
	}
	sm := &statusMenu{IssueID: issue.ID, Title: issue.Title, Items: items, Mouse: mouse.NewHandler()}
	sm.Modal = m.createStatusMenuModal(sm, issue)
	sm.Modal.Reset()
	m.StatusMenu = sm
	return m, nil
}

func (m *Model) createStatusMenuModal(sm *statusMenu, issue *models.Issue) *modal.Modal {
	md := m.newModal(fmt.Sprintf("%s · %s", issue.ID, issue.Status), ModalTypeConfirmation,
		modal.WithWidth(50),
		modal.WithHints(false),
	)
	md.AddSection(modal.Text(truncateString(issue.Title, 44)))
	md.AddSection(modal.Spacer())
	items := make([]modal.ListItem, len(sm.Items))
	for i, it := range sm.Items {
		items[i] = modal.ListItem{ID: fmt.Sprintf("status-%d", i), Label: fmt.Sprintf("%d  %s", i+1, it.Label)}
	}
	md.AddSection(modal.List("status-list", items, &sm.Cursor, modal.WithMaxVisible(len(items))))
	md.AddSection(modal.Spacer())
	md.AddSection(modal.Text("j/k move · enter or 1-9 pick · esc cancel"))
	return md
}

func (m *Model) closeStatusMenu() { m.StatusMenu = nil }

// handleStatusMenuKey owns every key while the menu is open.
func (m Model) handleStatusMenuKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	sm := m.StatusMenu
	switch key := msg.String(); key {
	case "esc", "q":
		m.closeStatusMenu()
	case "j", "down", "tab":
		if sm.Cursor < len(sm.Items)-1 {
			sm.Cursor++
		}
	case "k", "up", "shift+tab":
		if sm.Cursor > 0 {
			sm.Cursor--
		}
	case "enter":
		return m.runStatusMenuItem(sm.Cursor)
	default:
		if n, err := strconv.Atoi(key); err == nil && n >= 1 && n <= len(sm.Items) {
			return m.runStatusMenuItem(n - 1)
		}
	}
	return m, nil
}

func (m Model) handleStatusMenuMouse(msg tea.MouseMsg, isLeftClick bool) (tea.Model, tea.Cmd) {
	sm := m.StatusMenu
	action := sm.Modal.HandleMouse(msg, sm.Mouse)
	if !isLeftClick {
		return m, nil
	}
	if idx, ok := strings.CutPrefix(action, "status-"); ok {
		if n, err := strconv.Atoi(idx); err == nil {
			return m.runStatusMenuItem(n)
		}
	}
	if action == "cancel" {
		m.closeStatusMenu()
	}
	return m, nil
}

func (m Model) runStatusMenuItem(idx int) (tea.Model, tea.Cmd) {
	sm := m.StatusMenu
	if idx < 0 || idx >= len(sm.Items) {
		return m, nil
	}
	action, issueID := sm.Items[idx].Action, sm.IssueID
	m.closeStatusMenu()

	switch action {
	case statusMenuReview:
		return m.markForReview()
	case statusMenuClose:
		return m.confirmClose()
	case statusMenuReopen:
		return m.reopenIssue()
	case statusMenuApprove:
		return m.approveIssue()
	case statusMenuHold, statusMenuUnhold:
		return m.setHold(issueID, action == statusMenuHold)
	case statusMenuStop:
		return m.stopIssue(issueID)
	}

	issue, err := m.DB.GetIssue(issueID)
	if err != nil {
		return m, m.issueWriteFailure(string(action), err)
	}
	var to models.Status
	var logAction models.ActionType
	var logMsg string
	switch action {
	case statusMenuStart:
		to, logAction, logMsg = models.StatusInProgress, models.ActionStart, "Started work"
		issue.ImplementerSession = m.SessionID
	case statusMenuBlock:
		to, logAction, logMsg = models.StatusBlocked, models.ActionBlock, "Blocked"
	case statusMenuUnblock:
		to, logAction, logMsg = models.StatusOpen, models.ActionUnblock, "Unblocked"
	default:
		return m, nil
	}
	if !workflow.DefaultMachine().IsValidTransition(issue.Status, to) {
		return m, m.statusNote(fmt.Sprintf("Cannot %s %s from %s", action, issueID, issue.Status), true)
	}
	issue.Status = to
	if err := m.DB.UpdateIssueLogged(issue, m.SessionID, logAction); err != nil {
		return m, m.issueWriteFailure(string(action), err)
	}
	if action == statusMenuStart {
		_ = m.DB.RecordSessionAction(issueID, m.SessionID, models.ActionSessionStarted)
	}
	_ = m.DB.AddLog(&models.Log{IssueID: issueID, SessionID: m.SessionID, Message: logMsg, Type: models.LogTypeProgress})
	m.wakeSync()
	return m, m.afterStatusChange(fmt.Sprintf("%s → %s", issueID, to))
}

func (m Model) stopIssue(issueID string) (tea.Model, tea.Cmd) {
	out, err := m.DB.ReleaseClaims([]db.ClaimRelease{{IssueID: issueID, LogMessage: "Reverted to open"}}, m.SessionID)
	if err == nil && len(out) == 1 && out[0].Err != nil {
		err = out[0].Err
	}
	if err != nil {
		return m, m.issueWriteFailure("stop", err)
	}
	if len(out) == 1 && out[0].Skipped {
		return m, m.statusNote(fmt.Sprintf("%s: %s", issueID, out[0].Reason), true)
	}
	m.wakeSync()
	return m, m.afterStatusChange(issueID + " → open")
}

func (m Model) setHold(issueID string, hold bool) (tea.Model, tea.Cmd) {
	change := models.LabelChange{Remove: []string{HoldLabel}}
	note := issueID + " released from hold"
	if hold {
		change = models.LabelChange{Add: []string{HoldLabel}}
		note = issueID + " on hold"
	}
	if _, err := m.DB.MutateIssueLogged(issueID, m.SessionID, nil, change, "", nil); err != nil {
		return m, m.issueWriteFailure("change hold", err)
	}
	m.wakeSync()
	return m, m.afterStatusChange(note)
}

func (m *Model) statusNote(msg string, isErr bool) tea.Cmd {
	m.StatusMessage = msg
	m.StatusIsError = isErr
	return tea.Tick(2*time.Second, func(time.Time) tea.Msg { return ClearStatusMsg{} })
}

func (m *Model) afterStatusChange(note string) tea.Cmd {
	cmds := []tea.Cmd{m.statusNote(note, false), m.fetchData()}
	if m.TaskListMode == TaskListModeBoard && m.BoardMode.Board != nil {
		cmds = append(cmds, m.fetchBoardIssues(m.BoardMode.Board.ID))
	}
	if md := m.CurrentModal(); md != nil {
		cmds = append(cmds, m.fetchIssueDetails(md.IssueID))
	}
	return tea.Batch(cmds...)
}
