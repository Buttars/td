package monitor

import (
	"os"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/marcus/td/internal/hooks"
	"github.com/marcus/td/internal/models"
)

// HookFinishedMsg reports that an external hook command returned control.
type HookFinishedMsg struct {
	Env string
	Err error
}

func runHook(env, issueID string) tea.Cmd {
	cmd := hooks.Command(env, issueID)
	if cmd == nil {
		return nil
	}
	// Lets the hook tell it owns the terminal until it exits.
	cmd.Env = append(os.Environ(), "TD_MONITOR=1")
	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		return HookFinishedMsg{Env: env, Err: err}
	})
}

// reviewExternal hands the terminal to TD_REVIEW_COMMAND.
func (m Model) reviewExternal() (tea.Model, tea.Cmd) {
	return m.runExternal(hooks.ReviewEnv, "review issues")
}

// goExternal hands the terminal to TD_GO_COMMAND.
func (m Model) goExternal() (tea.Model, tea.Cmd) {
	return m.runExternal(hooks.GoEnv, "jump to an issue's agent")
}

// runExternal runs the hook in env for the modal's issue, or the selected
// row's; purpose completes the hint shown when env is unset.
func (m Model) runExternal(env, purpose string) (tea.Model, tea.Cmd) {
	var issueID string
	if modal := m.CurrentModal(); modal != nil && modal.Issue != nil {
		issueID = modal.Issue.ID
	} else {
		issueID = m.SelectedIssueID(m.ActivePanel)
	}
	if issueID == "" {
		return m, nil
	}
	cmd := runHook(env, issueID)
	if cmd == nil {
		m.StatusMessage = "Set " + env + " to " + purpose
		m.StatusIsError = true
		return m, tea.Tick(2*time.Second, func(t time.Time) tea.Msg { return ClearStatusMsg{} })
	}
	return m, cmd
}

func (m Model) handleHookFinished(msg HookFinishedMsg) (tea.Model, tea.Cmd) {
	if msg.Err != nil {
		m.StatusMessage = msg.Env + " failed: " + msg.Err.Error() + " (details: ai-ws log)"
		m.StatusIsError = true
		return m, tea.Batch(m.fetchData(), tea.Tick(3*time.Second, func(t time.Time) tea.Msg { return ClearStatusMsg{} }))
	}
	return m, m.fetchData()
}

// withCloseHook runs TD_CLOSE_HOOK after cmd when the action closed issueID.
func (m Model) withCloseHook(issueID string, wasClosed bool, model tea.Model, cmd tea.Cmd) (tea.Model, tea.Cmd) {
	if wasClosed || issueID == "" {
		return model, cmd
	}
	issue, err := m.DB.GetIssue(issueID)
	if err != nil || issue == nil || issue.Status != models.StatusClosed {
		return model, cmd
	}
	hook := runHook(hooks.CloseEnv, issueID)
	if hook == nil {
		return model, cmd
	}
	return model, tea.Sequence(cmd, hook)
}

func (m Model) issueClosed(issueID string) bool {
	if issueID == "" {
		return false
	}
	issue, err := m.DB.GetIssue(issueID)
	return err == nil && issue != nil && issue.Status == models.StatusClosed
}
