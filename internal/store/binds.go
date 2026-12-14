package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// listLimit is how many rows one statement writes, and how many members a list binds one by one: at
// fifteen values a row, well inside the 32,766 parameters SQLite binds and the 65,535 PostgreSQL does.
const listLimit = 1000

// execer is what a statement runs on: the database, or a transaction on it, and the time it stamps.
type execer interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *row
	now() time.Time
}

// inMember is what an IN list holds: a value, or a row value such as (node_key, ref), which a NodeRef
// is and a []any of one width over strings and int64s is.
type inMember interface {
	string | int64 | NodeRef | []any
}

// inValues renders values as a parenthesized IN list and its arguments. A list past listLimit is bound
// once, as JSON; a shorter one keeps the plans its exact members get. An empty one matches nothing,
// except that an empty list of []any rows has no width to match and must not be rendered.
func inValues[T inMember](values []T) (string, []any) {
	rows := make([][]any, len(values))
	for i, v := range values {
		switch v := any(v).(type) {
		case NodeRef:
			rows[i] = []any{v.NodeKey, v.Ref}
		case []any:
			rows[i] = v
		default:
			rows[i] = []any{v}
		}
	}
	var zero T
	if len(rows) == 0 {
		switch any(zero).(type) {
		case NodeRef:
			return "(SELECT CAST(NULL AS TEXT), CAST(NULL AS TEXT) WHERE false)", nil
		case int64:
			return "(SELECT CAST(NULL AS BIGINT) WHERE false)", nil
		}
		return "(SELECT CAST(NULL AS TEXT) WHERE false)", nil
	}
	if len(rows) > listLimit {
		return jsonValues(rows)
	}
	if width := len(rows[0]); width > 1 {
		types := make([]string, width)
		for c, v := range rows[0] {
			types[c] = "TEXT"
			if _, number := v.(int64); number {
				types[c] = "BIGINT"
			}
		}
		list, args := valuesOf(types, rows)
		return "(" + list + ")", args
	}
	args := make([]any, len(rows))
	for i, r := range rows {
		args[i] = r[0]
	}
	return "(" + strings.Repeat("?, ", len(rows)-1) + "?)", args
}

// valuesOf renders rows as a VALUES list, each column cast to the SQL type types names: PostgreSQL types
// a parameter by where it is used, and a column of a VALUES list, a NULL above all, says nothing.
func valuesOf(types []string, rows [][]any) (string, []any) {
	columns := make([]string, len(types))
	for c, t := range types {
		columns[c] = "CAST(? AS " + t + ")"
	}
	row := "(" + strings.Join(columns, ", ") + ")"
	args := make([]any, 0, len(rows)*len(types))
	for _, r := range rows {
		args = append(args, r...)
	}
	return "VALUES " + strings.Repeat(row+", ", len(rows)-1) + row, args
}

// jsonValues binds rows as one JSON parameter, a row value as an object of columns c0, c1 and so on,
// each read back as the type the first row holds: PostgreSQL compares no number with text.
func jsonValues(rows [][]any) (string, []any) {
	members := make([]any, len(rows))
	for i, r := range rows {
		if len(r) == 1 {
			members[i] = r[0]
			continue
		}
		object := make(map[string]any, len(r))
		for c, v := range r {
			object[fmt.Sprintf("c%d", c)] = v
		}
		members[i] = object
	}
	// Strings and numbers always encode.
	encoded, _ := json.Marshal(members)
	columns := make([]string, len(rows[0]))
	for c, v := range rows[0] {
		columns[c] = fmt.Sprintf("json_extract(value, '$.c%d')", c)
		if len(rows[0]) == 1 {
			columns[c] = "value"
		}
		if _, number := v.(int64); number {
			columns[c] = "CAST(" + columns[c] + " AS BIGINT)"
		}
	}
	return "(SELECT " + strings.Join(columns, ", ") + " FROM json_each(?))", []any{string(encoded)}
}

// inList renders a lower-cased IN list, because GitHub treats account names case-insensitively and
// so must this.
func inList(names []string) (string, []any) {
	lowered := make([]string, len(names))
	for i, n := range names {
		lowered[i] = strings.ToLower(n)
	}
	return inValues(lowered)
}

// insertRows writes rows in statements of listLimit, each head, its VALUES, then tail. Every row must hold
// as many values as the first. Given returned, tail ends in RETURNING, and returned reads each row.
func insertRows(db execer, head string, rows [][]any, tail string, returned ...func(*sql.Rows) error) error {
	for batch := range slices.Chunk(rows, listLimit) {
		row := "(" + strings.Repeat("?, ", len(batch[0])-1) + "?)"
		args := make([]any, 0, len(batch)*len(batch[0]))
		for _, r := range batch {
			args = append(args, r...)
		}
		query := head + " VALUES " + strings.Repeat(row+", ", len(batch)-1) + row + " " + tail
		if len(returned) == 0 {
			if _, err := db.Exec(query, args...); err != nil {
				return err
			}
			continue
		}
		written, err := db.Query(query, args...)
		if err != nil {
			return err
		}
		if _, err := collectRows(written, func(r *sql.Rows) (struct{}, error) { return struct{}{}, returned[0](r) }); err != nil {
			return err
		}
	}
	return nil
}

// execIn runs query, which ends in IN, once for each listLimit of values, after args, and reports how
// many rows it changed.
func execIn[T inMember](db execer, query string, args []any, values []T) (int, error) {
	n := 0
	for batch := range slices.Chunk(values, listLimit) {
		list, listArgs := inValues(batch)
		res, err := db.Exec(query+list, append(slices.Clone(args), listArgs...)...)
		if err != nil {
			return n, err
		}
		n += affectedRows(res)
	}
	return n, nil
}

// lastByKey keeps, of rows naming one key, the last in place of the first, as one upsert each would
// leave them: PostgreSQL refuses a statement that names one row twice.
func lastByKey[R any, K comparable](rows []R, key func(R) K) []R {
	out := make([]R, 0, len(rows))
	at := make(map[K]int, len(rows))
	for _, r := range rows {
		k := key(r)
		if i, ok := at[k]; ok {
			out[i] = r
			continue
		}
		at[k] = len(out)
		out = append(out, r)
	}
	return out
}
