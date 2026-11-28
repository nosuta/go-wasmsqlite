//go:build js && wasm

package webtest

import (
	"database/sql"
	"testing"

	_ "github.com/nosuta/go-wasmsqlite"
)

// TestReopenDatabase opens, closes, and reopens the database in one Worker.
//
// This is the shape of a startup after a page reload races the previous page's
// OPFS access handle (crbug.com/453704691): the first open fails, the
// application closes the handle and retries, and the retry gets a fresh
// database/sql connection. sqlite3InitModule() may run only once per Worker, so
// the driver must hand every connection the same SQLite module — before that,
// the retry died inside the module loader with "sqlite3InitModuleState is
// missing" / "Cannot read properties of undefined (reading 'has')".
func TestReopenDatabase(t *testing.T) {
	open := func() *sql.DB {
		db, err := sql.Open("wasmsqlite", "file=/reopen-test.db")
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		// OPFS supports a single connection; database/sql must not open a second.
		db.SetMaxOpenConns(1)
		return db
	}

	db := open()
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS reopen (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	db = open()
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM reopen").Scan(&n); err != nil {
		t.Fatalf("reopen query: %v", err)
	}
}
