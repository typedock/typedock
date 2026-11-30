package db

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/typedock/typedock/internal/core"
)

func TestRebindForDriver(t *testing.T) {
	q := `SELECT * FROM posts WHERE slug = ? AND title != 'what? ''really?''' AND status = ?`
	if got := RebindForDriver("sqlite", q); got != q {
		t.Fatalf("sqlite query should remain unchanged, got %q", got)
	}
	wantPG := `SELECT * FROM posts WHERE slug = $1 AND title != 'what? ''really?''' AND status = $2`
	if got := RebindForDriver("postgres", q); got != wantPG {
		t.Fatalf("postgres rebind mismatch:\ngot:  %q\nwant: %q", got, wantPG)
	}
}

func TestTranslateDDL(t *testing.T) {
	ddl := `CREATE TABLE demo (id VARCHAR(36) PRIMARY KEY, created_at DATETIME NOT NULL)`
	pg := TranslateDDL("postgres", ddl)
	if !strings.Contains(pg, "TIMESTAMP") || strings.Contains(pg, "DATETIME") {
		t.Fatalf("postgres DDL did not translate DATETIME: %s", pg)
	}
	my := TranslateDDL("mysql", ddl)
	if !strings.Contains(my, "ENGINE=InnoDB") || !strings.Contains(my, "utf8mb4") {
		t.Fatalf("mysql DDL missing InnoDB/utf8mb4: %s", my)
	}
}

func TestLibSQLHranaHTTPDriver(t *testing.T) {
	var seenAuth string
	var seenSQL []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/pipeline" {
			http.NotFound(w, r)
			return
		}
		seenAuth = r.Header.Get("Authorization")
		var req hranaPipelineReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sqlStr := ""
		if len(req.Requests) > 0 && req.Requests[0].Stmt != nil {
			sqlStr = req.Requests[0].Stmt.SQL
			seenSQL = append(seenSQL, sqlStr)
		}

		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(sqlStr, "SELECT 1"):
			_, _ = w.Write([]byte(`{"results":[{"type":"ok","response":{"type":"execute","result":{"cols":[{"name":"1"}],"rows":[[{"type":"integer","value":"1"}]],"affected_row_count":0}}},{"type":"ok","response":{"type":"close"}}]}`))
		case strings.HasPrefix(sqlStr, "INSERT"):
			_, _ = w.Write([]byte(`{"results":[{"type":"ok","response":{"type":"execute","result":{"cols":[],"rows":[],"affected_row_count":1,"last_insert_rowid":"42"}}},{"type":"ok","response":{"type":"close"}}]}`))
		case strings.HasPrefix(sqlStr, "SELECT id, title"):
			_, _ = w.Write([]byte(`{"results":[{"type":"ok","response":{"type":"execute","result":{"cols":[{"name":"id"},{"name":"title"},{"name":"views"}],"rows":[[{"type":"text","value":"p1"},{"type":"text","value":"Hello Turso"},{"type":"integer","value":"99"}]],"affected_row_count":0}}},{"type":"ok","response":{"type":"close"}}]}`))
		default:
			_, _ = w.Write([]byte(`{"results":[{"type":"ok","response":{"type":"execute","result":{"cols":[],"rows":[],"affected_row_count":0}}},{"type":"ok","response":{"type":"close"}}]}`))
		}
	}))
	defer srv.Close()

	database, err := Open(&core.Config{
		DBDriver:    "libsql",
		DBURL:       srv.URL,
		DBAuthToken: "turso-secret-token",
	})
	if err != nil {
		t.Fatalf("open libsql: %v", err)
	}
	defer database.Close()

	if seenAuth != "Bearer turso-secret-token" {
		t.Fatalf("expected Bearer auth header, got %q", seenAuth)
	}

	res, err := database.Exec(`INSERT INTO posts (id, title) VALUES (?, ?)`, "p1", "Hello Turso")
	if err != nil {
		t.Fatalf("libsql exec: %v", err)
	}
	if aff, _ := res.RowsAffected(); aff != 1 {
		t.Fatalf("expected affected=1, got %d", aff)
	}
	if lid, _ := res.LastInsertId(); lid != 42 {
		t.Fatalf("expected lastInsertId=42, got %d", lid)
	}

	var id, title string
	var views int
	if err := database.QueryRow(`SELECT id, title, views FROM posts WHERE id = ?`, "p1").Scan(&id, &title, &views); err != nil {
		t.Fatalf("libsql queryrow: %v", err)
	}
	if id != "p1" || title != "Hello Turso" || views != 99 {
		t.Fatalf("unexpected row: id=%q title=%q views=%d", id, title, views)
	}
	if len(seenSQL) < 3 {
		t.Fatalf("expected at least 3 hrana requests, got %d", len(seenSQL))
	}
}
