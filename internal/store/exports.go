package store

import (
	"database/sql"
	"fmt"
	"time"
)

// exportDDL keeps each pull request a query export opened in the home repository, and what became of
// it as last read. A NULL is not known yet, never "none": a pull request nobody has read is not open.
const exportDDL = `
CREATE TABLE IF NOT EXISTS abom_query_export (
  repository      TEXT NOT NULL,
  number          INTEGER NOT NULL,
  query_id        TEXT NOT NULL,
  query_version   TEXT NOT NULL,
  bundle_sha256   TEXT NOT NULL,
  url             TEXT NOT NULL,
  branch          TEXT NOT NULL,
  decision        TEXT NOT NULL,
  opened_at       TEXT NOT NULL,
  state           TEXT,
  head_sha        TEXT,
  merge_sha       TEXT,
  merged_at       TEXT,
  test_conclusion TEXT,
  test_url        TEXT,
  release_tag     TEXT,
  release_url     TEXT,
  released_at     TEXT,
  checked_at      TEXT,
  PRIMARY KEY (repository, number)
);
CREATE INDEX IF NOT EXISTS idx_query_export_query ON abom_query_export(query_id, opened_at);`

// ExportStore keeps the pull requests query exports opened in the home repository.
type ExportStore interface {
	// RecordExport keeps an export's pull request. One kept already keeps when it opened, and takes
	// this export's decision: exporting the same bundle again answers the same pull request, which is
	// open, so one kept as closed is read again.
	RecordExport(e QueryExport) error
	// QueryExports are a query's exports, newest first.
	QueryExports(query string) ([]QueryExport, error)
	// UnsettledExports are the exports never read, open, or merged into no release yet.
	UnsettledExports() ([]QueryExport, error)
	// SettleExport keeps what was last read of an export's pull request.
	SettleExport(repository string, number int, s ExportStatus) error
	// ReopenExport has an export closed unmerged read again, its pull request having been reopened; one
	// merged cannot reopen. It answers whether one was.
	ReopenExport(repository string, number int) (bool, error)
}

// QueryExport is one pull request an export opened.
type QueryExport struct {
	Query, Version, Bundle string
	Repository             string
	Number                 int
	URL, Branch, Decision  string
	OpenedAt               time.Time
	ExportStatus
}

// ExportStatus is what became of an export's pull request as last read: open, merged or closed
// unmerged; its tests; and the first release holding its merge. Empty and zero are not known, and
// CheckedAt is zero until it has been read.
type ExportStatus struct {
	State, Head, MergeSHA   string
	MergedAt                time.Time
	TestConclusion, TestURL string
	ReleaseTag, ReleaseURL  string
	ReleasedAt              time.Time
	CheckedAt               time.Time
}

const exportColumns = `repository, number, query_id, query_version, bundle_sha256, url, branch, decision, opened_at,
  COALESCE(state, ''), COALESCE(head_sha, ''), COALESCE(merge_sha, ''), COALESCE(merged_at, ''),
  COALESCE(test_conclusion, ''), COALESCE(test_url, ''), COALESCE(release_tag, ''), COALESCE(release_url, ''),
  COALESCE(released_at, ''), COALESCE(checked_at, '')`

func (s *Store) RecordExport(e QueryExport) error {
	_, err := s.db.Exec(`INSERT INTO abom_query_export
		(repository, number, query_id, query_version, bundle_sha256, url, branch, decision, opened_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (repository, number) DO UPDATE SET query_id = excluded.query_id,
		  query_version = excluded.query_version, bundle_sha256 = excluded.bundle_sha256, url = excluded.url,
		  branch = excluded.branch, decision = excluded.decision,
		  checked_at = CASE WHEN abom_query_export.state = 'closed' THEN NULL ELSE abom_query_export.checked_at END`,
		e.Repository, e.Number, e.Query, e.Version, e.Bundle, e.URL, e.Branch, e.Decision, exportTime(e.OpenedAt))
	if err != nil {
		return fmt.Errorf("recording the export of %s %s as %s#%d: %w", e.Query, e.Version, e.Repository, e.Number, err)
	}
	return nil
}

func (s *Store) QueryExports(query string) ([]QueryExport, error) {
	return s.exportRows("reading the exports of "+query,
		`WHERE query_id = ? ORDER BY opened_at DESC, number DESC`, query)
}

func (s *Store) UnsettledExports() ([]QueryExport, error) {
	return s.exportRows("reading unsettled exports", `WHERE checked_at IS NULL OR state = 'open'
		OR (state = 'merged' AND release_tag IS NULL) ORDER BY opened_at, number`)
}

func (s *Store) SettleExport(repository string, number int, st ExportStatus) error {
	_, err := s.db.Exec(`UPDATE abom_query_export SET state = ?, head_sha = ?, merge_sha = ?, merged_at = ?,
		test_conclusion = ?, test_url = ?, release_tag = ?, release_url = ?, released_at = ?, checked_at = ?
		WHERE repository = ? AND number = ?`,
		nullable(st.State), nullable(st.Head), nullable(st.MergeSHA), exportTime(st.MergedAt),
		nullable(st.TestConclusion), nullable(st.TestURL), nullable(st.ReleaseTag), nullable(st.ReleaseURL),
		exportTime(st.ReleasedAt), exportTime(st.CheckedAt), repository, number)
	if err != nil {
		return fmt.Errorf("keeping the status of %s#%d: %w", repository, number, err)
	}
	return nil
}

func (s *Store) ReopenExport(repository string, number int) (bool, error) {
	res, err := s.db.Exec(`UPDATE abom_query_export SET checked_at = NULL
		WHERE repository = ? AND number = ? AND state = 'closed'`, repository, number)
	if err != nil {
		return false, fmt.Errorf("reopening %s#%d: %w", repository, number, err)
	}
	reopened, err := res.RowsAffected()
	return reopened > 0, err
}

func (s *Store) exportRows(what, where string, args ...any) ([]QueryExport, error) {
	rows, err := s.db.Query(`SELECT `+exportColumns+` FROM abom_query_export `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer rows.Close()
	out := []QueryExport{}
	for rows.Next() {
		var e QueryExport
		var opened, mergedAt, releasedAt, checkedAt string
		if err := rows.Scan(&e.Repository, &e.Number, &e.Query, &e.Version, &e.Bundle, &e.URL, &e.Branch, &e.Decision,
			&opened, &e.State, &e.Head, &e.MergeSHA, &mergedAt, &e.TestConclusion, &e.TestURL, &e.ReleaseTag,
			&e.ReleaseURL, &releasedAt, &checkedAt); err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		for _, f := range []struct {
			text string
			into *time.Time
		}{{opened, &e.OpenedAt}, {mergedAt, &e.MergedAt}, {releasedAt, &e.ReleasedAt}, {checkedAt, &e.CheckedAt}} {
			if *f.into, err = exportParse(f.text); err != nil {
				return nil, fmt.Errorf("%s: %w", what, err)
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// exportTime writes a time so that text order is time order; zero is NULL, not known.
func exportTime(t time.Time) sql.NullString {
	if t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: sessionTime(t), Valid: true}
}

func exportParse(text string) (time.Time, error) {
	if text == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, text)
}
