package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"sync"
	"testing"
)

type spyDriver struct {
	mu      sync.Mutex
	queries []string
}

func (d *spyDriver) record(q string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queries = append(d.queries, q)
}

func (d *spyDriver) Open(name string) (driver.Conn, error) {
	return &spyConn{drv: d}, nil
}

type spyConn struct{ drv *spyDriver }

func (c *spyConn) Prepare(query string) (driver.Stmt, error) {
	c.drv.record(query)
	return &spyStmt{}, nil
}
func (c *spyConn) Close() error              { return nil }
func (c *spyConn) Begin() (driver.Tx, error) { return &spyTx{}, nil }
func (c *spyConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.drv.record(query)
	return driver.RowsAffected(1), nil
}
func (c *spyConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.drv.record(query)
	return &spyRows{}, nil
}

type spyTx struct{}

func (t *spyTx) Commit() error   { return nil }
func (t *spyTx) Rollback() error { return nil }

type spyStmt struct{}

func (s *spyStmt) Close() error                                 { return nil }
func (s *spyStmt) NumInput() int                                { return -1 }
func (s *spyStmt) Exec(_ []driver.Value) (driver.Result, error) { return driver.RowsAffected(1), nil }
func (s *spyStmt) Query(_ []driver.Value) (driver.Rows, error)  { return &spyRows{}, nil }

type spyRows struct{}

func (r *spyRows) Columns() []string           { return []string{"id"} }
func (r *spyRows) Close() error                { return nil }
func (r *spyRows) Next(_ []driver.Value) error { return io.EOF }

var (
	spyOnce sync.Once
	spyInst = &spyDriver{}
)

func TestTxRebindsQueriesForPostgres(t *testing.T) {
	spyOnce.Do(func() {
		sql.Register("typedock_spy_pg", spyInst)
	})
	rawDB, err := sql.Open("typedock_spy_pg", "")
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()

	spyInst.mu.Lock()
	spyInst.queries = nil
	spyInst.mu.Unlock()

	pgDB := &DB{sqlDB: rawDB, Driver: "postgres"}
	tx, err := pgDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`DELETE FROM menu_items WHERE menu_id = ?`, "m1"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO menu_items (id, menu_id, label) VALUES (?, ?, ?)`, "i1", "m1", "Home"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	spyInst.mu.Lock()
	got := append([]string(nil), spyInst.queries...)
	spyInst.mu.Unlock()

	want := []string{
		`DELETE FROM menu_items WHERE menu_id = $1`,
		`INSERT INTO menu_items (id, menu_id, label) VALUES ($1, $2, $3)`,
	}
	if len(got) != len(want) {
		t.Fatalf("recorded %d queries, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("query[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}
