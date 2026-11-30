package store

import "strings"

// indexClaimOrder indexes the queue by status, then in claim order, so a claim reads the rows it takes
// rather than sorting every pending one. Status leads because SQLite will not prove a partial index's
// condition from a claim's filters; on PostgreSQL the keys are the claim's as translated, NULLs placement
// included, or the index serves no claim.
func (s *Store) indexClaimOrder() error {
	const index = `CREATE INDEX IF NOT EXISTS idx_frontier_claim_order ON abom_frontier (status, `
	order := frontierClaimOrder
	if s.db.postgres {
		translated, err := postgresSQL(`SELECT 1 FROM abom_frontier ORDER BY ` + frontierClaimOrder)
		if err != nil {
			return err
		}
		order = translated[strings.Index(translated, "ORDER BY")+len("ORDER BY"):]
	}
	_, err := s.db.raw.Exec(index + strings.Join(orderKeys(order), ", ") + `)`)
	return err
}

// orderKeys splits an ORDER BY list into index keys: each expression parenthesized, as an index
// requires of anything but a column, and its direction and NULLs placement kept outside.
func orderKeys(order string) []string {
	var keys []string
	depth, start := 0, 0
	for i, r := range order {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				keys = append(keys, order[start:i])
				start = i + 1
			}
		}
	}
	keys = append(keys, order[start:])
	for i, key := range keys {
		key = strings.TrimSpace(key)
		placement := ""
		for trimmed := true; trimmed; {
			trimmed = false
			for _, tail := range []string{" NULLS FIRST", " NULLS LAST", " ASC", " DESC"} {
				if strings.HasSuffix(key, tail) {
					key, placement, trimmed = strings.TrimSuffix(key, tail), tail+placement, true
				}
			}
		}
		keys[i] = "(" + key + ")" + placement
	}
	return keys
}
