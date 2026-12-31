package store

import (
	"database/sql"
	"errors"
)

// Approved script sources: the version of a script the user approved, for
// scripts that declare `approval: source`. It runs until a newer one is
// approved, whatever the file holds.

const automationSourceSchema = `
CREATE TABLE IF NOT EXISTS automation_approved_sources (
        repositoryId TEXT NOT NULL,
        scriptPath   TEXT NOT NULL,
        source       TEXT NOT NULL,
        sourceHash   TEXT NOT NULL,
        approvalId   TEXT NOT NULL,
        approvedAt   INTEGER NOT NULL,
        PRIMARY KEY (repositoryId, scriptPath)
      );`

// AutomationApprovedSource is the approved version of one script.
type AutomationApprovedSource struct {
	RepositoryID string
	ScriptPath   string
	Source       []byte
	SourceHash   string
	// ApprovalID is the card it was approved with, "" for the browser's
	// automation view.
	ApprovalID string
	ApprovedAt int64
}

// AutomationApprovedSource returns a script's approved version, nil for none.
func (s *Store) AutomationApprovedSource(repositoryID, scriptPath string) (*AutomationApprovedSource, error) {
	a := AutomationApprovedSource{RepositoryID: repositoryID, ScriptPath: scriptPath}
	err := s.db.QueryRow(`SELECT source, sourceHash, approvalId, approvedAt FROM automation_approved_sources
WHERE repositoryId = ? AND scriptPath = ?`, repositoryID, scriptPath).Scan(&a.Source, &a.SourceHash, &a.ApprovalID, &a.ApprovedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// ApproveAutomationSource makes a the script's approved version if the current
// one still has baseHash ("" for none), and reports whether it did.
func (s *Store) ApproveAutomationSource(a AutomationApprovedSource, baseHash string) (bool, error) {
	query := `INSERT INTO automation_approved_sources (source, sourceHash, approvalId, approvedAt, repositoryId, scriptPath)
VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`
	args := []any{string(a.Source), a.SourceHash, a.ApprovalID, s.now().UnixMilli(), a.RepositoryID, a.ScriptPath}
	if baseHash != "" {
		query = `UPDATE automation_approved_sources SET source = ?, sourceHash = ?, approvalId = ?, approvedAt = ?
WHERE repositoryId = ? AND scriptPath = ? AND sourceHash = ?`
		args = append(args, baseHash)
	}
	result, err := s.db.Exec(query, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
