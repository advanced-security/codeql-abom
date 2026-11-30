package store

import (
	"database/sql"
	"strings"
)

// OwnedRepositoriesOf names the owned repositories of the accounts named, so a listing queues its own
// account without reading every other account's again.
func (s *Store) OwnedRepositoriesOf(owners ...string) ([]string, error) {
	if len(owners) == 0 {
		return []string{}, nil
	}
	if ok, err := s.scopeActionable(); err != nil || !ok {
		return []string{}, err
	}
	lowered := make([]string, 0, len(owners))
	for _, o := range owners {
		lowered = append(lowered, strings.ToLower(o))
	}
	list, args := inValues(lowered)
	return queryAll(s, "reading owned repositories", func(r *sql.Rows) (string, error) {
		var name string
		return name, r.Scan(&name)
	}, `SELECT r.repository_full_name FROM repository r
	     WHERE LOWER(SUBSTR(r.repository_full_name, 1, INSTR(r.repository_full_name, '/') - 1)) IN `+list+`
	       AND `+ownedFullName("r.repository_full_name")+`
	     ORDER BY r.repository_full_name`, args...)
}
