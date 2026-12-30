package store

// Pending preapprovals: script approval requests (scripts_preapprove) the user
// has not decided yet. The card itself lives in memory, so the daemon raises it
// again from this row after a restart.

const automationPreapprovalSchema = `
CREATE TABLE IF NOT EXISTS automation_preapprovals (
        approvalId       TEXT PRIMARY KEY,
        sessionId        TEXT NOT NULL,
        workspaceCwd     TEXT NOT NULL,
        scriptPath       TEXT NOT NULL,
        registerSchedule INTEGER NOT NULL,
        createdAt        INTEGER NOT NULL
      );`

// AutomationPreapproval is one undecided script approval request.
type AutomationPreapproval struct {
	ApprovalID       string
	SessionID        string
	WorkspaceCWD     string
	ScriptPath       string
	RegisterSchedule bool
	CreatedAt        int64
}

func (s *Store) AddAutomationPreapproval(p AutomationPreapproval) error {
	_, err := s.db.Exec(`INSERT INTO automation_preapprovals (approvalId, sessionId, workspaceCwd, scriptPath, registerSchedule, createdAt)
VALUES (?, ?, ?, ?, ?, ?)`, p.ApprovalID, p.SessionID, p.WorkspaceCWD, p.ScriptPath, p.RegisterSchedule, s.now().UnixMilli())
	return err
}

func (s *Store) DeleteAutomationPreapproval(approvalID string) error {
	_, err := s.db.Exec("DELETE FROM automation_preapprovals WHERE approvalId = ?", approvalID)
	return err
}

// AutomationPreapprovals lists the undecided requests, oldest first.
func (s *Store) AutomationPreapprovals() ([]AutomationPreapproval, error) {
	rows, err := s.db.Query(`SELECT approvalId, sessionId, workspaceCwd, scriptPath, registerSchedule, createdAt
FROM automation_preapprovals ORDER BY createdAt, approvalId`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AutomationPreapproval
	for rows.Next() {
		var p AutomationPreapproval
		if err := rows.Scan(&p.ApprovalID, &p.SessionID, &p.WorkspaceCWD, &p.ScriptPath, &p.RegisterSchedule, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
