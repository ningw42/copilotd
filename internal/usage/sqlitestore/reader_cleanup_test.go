package sqlitestore

import (
	"database/sql"
	"errors"
)

// Fail only the close result, retaining the real SQLite read and native close
// for both the Query and HTTP integration tests.
func NewCleanupFailureForTest(path string) *Reader {
	reader := NewReader(path)
	reader.closeDB = func(db *sql.DB) error {
		return errors.Join(db.Close(), errors.New("injected native cleanup failure at private/path"))
	}
	return reader
}
