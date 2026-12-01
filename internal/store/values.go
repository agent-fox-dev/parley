package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Nanos is *t as a query argument in nanoseconds since the epoch, NULL for
// nil.
func Nanos(t *time.Time) sql.NullInt64 {
	if t == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.UnixNano(), Valid: true}
}

// TimeOf is a nullable column of nanoseconds since the epoch as a UTC time,
// nil for NULL.
func TimeOf(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := time.Unix(0, n.Int64).UTC()
	return &t
}

// Args is ss as query arguments.
func Args(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// NullString is s as a query argument, NULL for "".
func NullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// Placeholders is n query placeholders separated by commas, for an IN list
// of n arguments.
func Placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// PrefixCondition is the condition that column matches one of patterns, and
// its arguments: a pattern ending in * matches the values that start with
// what comes before it, any other only itself. It is "" when every value
// matches, as with a lone * or no patterns. A prefix is compared as text,
// not with LIKE, whose _ and % a value may hold.
func PrefixCondition(column string, patterns []string) (string, []any) {
	var ors []string
	var args []any
	for _, entry := range patterns {
		prefix, ok := strings.CutSuffix(entry, "*")
		switch {
		case !ok:
			ors, args = append(ors, column+" = ?"), append(args, entry)
		case prefix == "":
			return "", nil
		default:
			ors, args = append(ors, "substr("+column+", 1, length(?)) = ?"), append(args, prefix, prefix)
		}
	}
	if len(ors) == 0 {
		return "", nil
	}
	return "(" + strings.Join(ors, " OR ") + ")", args
}

// IsUniqueViolation reports whether err is a write refused by a unique
// index or a primary key.
func IsUniqueViolation(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && (e.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE || e.Code() == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY)
}

// ReadTx runs fn in a read-only transaction of db, which sees one snapshot
// of the store. A read-only transaction begins deferred, not with the write
// lock the store's other transactions take (_txlock=immediate), so that it
// neither waits for a writer nor holds one up.
func ReadTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin a read: %w", err)
	}
	defer tx.Rollback()
	return fn(tx)
}
