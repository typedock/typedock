package db

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/net/websocket"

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
	var seenReplIdx []string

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
			seenReplIdx = append(seenReplIdx, req.Requests[0].Stmt.ReplicationIndex)
		}

		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(sqlStr, "SELECT 1"):
			_, _ = w.Write([]byte(`{"results":[{"type":"ok","response":{"type":"execute","result":{"cols":[{"name":"1"}],"rows":[[{"type":"integer","value":"1"}]],"affected_row_count":0}}},{"type":"ok","response":{"type":"close"}}]}`))
		case strings.HasPrefix(sqlStr, "INSERT"):
			_, _ = w.Write([]byte(`{"results":[{"type":"ok","response":{"type":"execute","result":{"cols":[],"rows":[],"affected_row_count":1,"last_insert_rowid":"42","replication_index":"7"}}},{"type":"ok","response":{"type":"close"}}]}`))
		case strings.HasPrefix(sqlStr, "SELECT id, title"):
			_, _ = w.Write([]byte(`{"results":[{"type":"ok","response":{"type":"execute","result":{"cols":[{"name":"id"},{"name":"title"},{"name":"views"},{"name":"raw"}],"rows":[[{"type":"text","value":"p1"},{"type":"text","value":"Hello Turso"},{"type":"integer","value":"99"},{"type":"blob","base64":"AAH/IGJpbmFyeQ"}]],"affected_row_count":0,"replication_index":"5"}}},{"type":"ok","response":{"type":"close"}}]}`))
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
	var raw []byte
	if err := database.QueryRow(`SELECT id, title, views, raw FROM posts WHERE id = ?`, "p1").Scan(&id, &title, &views, &raw); err != nil {
		t.Fatalf("libsql queryrow: %v", err)
	}
	if id != "p1" || title != "Hello Turso" || views != 99 || string(raw) != "\x00\x01\xff binary" {
		t.Fatalf("unexpected row: id=%q title=%q views=%d raw=%x", id, title, views, raw)
	}
	if len(seenSQL) < 3 {
		t.Fatalf("expected at least 3 hrana requests, got %d", len(seenSQL))
	}
	if seenReplIdx[0] != "" || seenReplIdx[1] != "" {
		t.Fatalf("expected empty replication_index before first write watermark, got %v", seenReplIdx)
	}
	if seenReplIdx[2] != "7" {
		t.Fatalf("expected read after write to send replication_index=7, got %q", seenReplIdx[2])
	}

	// Reopening the same endpoint (e.g. post-install hot reload) must retain the highest watermark (7, not regressed to 5).
	reopened, err := Open(&core.Config{
		DBDriver:    "libsql",
		DBURL:       srv.URL,
		DBAuthToken: "turso-secret-token",
	})
	if err != nil {
		t.Fatalf("reopen libsql: %v", err)
	}
	defer reopened.Close()
	if got := seenReplIdx[len(seenReplIdx)-1]; got != "7" {
		t.Fatalf("expected reopened ping to retain monotonic replication_index=7, got %q", got)
	}
}

func TestLibSQLHranaHTTPBatonTransaction(t *testing.T) {
	type seenReq struct {
		path     string
		baton    string
		sql      string
		hasClose bool
	}
	var mu sync.Mutex
	var log []seenReq

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req hranaPipelineReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		baton := ""
		if req.Baton != nil {
			baton = *req.Baton
		}
		sqlStr := ""
		hasClose := false
		for _, op := range req.Requests {
			if op.Type == "execute" && op.Stmt != nil {
				sqlStr = op.Stmt.SQL
			}
			if op.Type == "close" {
				hasClose = true
			}
		}
		mu.Lock()
		log = append(log, seenReq{path: r.URL.Path, baton: baton, sql: sqlStr, hasClose: hasClose})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch sqlStr {
		case "SELECT 1":
			_, _ = w.Write([]byte(`{"baton":null,"results":[{"type":"ok","response":{"type":"execute","result":{"cols":[{"name":"1"}],"rows":[[{"type":"integer","value":"1"}]]}}},{"type":"ok","response":{"type":"close"}}]}`))
		case "BEGIN":
			resp := map[string]any{
				"baton":    "baton-1",
				"base_url": srv.URL + "/sticky",
				"results": []any{
					map[string]any{"type": "ok", "response": map[string]any{"type": "execute", "result": map[string]any{"cols": []any{}, "rows": []any{}}}},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "INSERT INTO menus (id) VALUES (?)":
			_, _ = w.Write([]byte(`{"baton":"baton-2","results":[{"type":"ok","response":{"type":"execute","result":{"cols":[],"rows":[],"affected_row_count":1,"replication_index":"11"}}}]}`))
		case "COMMIT", "ROLLBACK":
			_, _ = w.Write([]byte(`{"baton":null,"results":[{"type":"ok","response":{"type":"execute","result":{"cols":[],"rows":[]}}},{"type":"ok","response":{"type":"close"}}]}`))
		default:
			_, _ = w.Write([]byte(`{"baton":null,"results":[{"type":"ok","response":{"type":"execute","result":{"cols":[],"rows":[]}}}]}`))
		}
	}))
	defer srv.Close()

	database, err := Open(&core.Config{
		DBDriver:    "libsql",
		DBURL:       srv.URL,
		DBAuthToken: "tok",
	})
	if err != nil {
		t.Fatalf("open libsql: %v", err)
	}
	defer database.Close()

	tx, err := database.Begin()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO menus (id) VALUES (?)`, "m1"); err != nil {
		t.Fatalf("tx exec: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("tx commit: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	// log[0]=SELECT 1, log[1]=BEGIN, log[2]=INSERT, log[3]=COMMIT
	if len(log) != 4 {
		t.Fatalf("expected 4 requests, got %d: %+v", len(log), log)
	}
	if log[1].sql != "BEGIN" || log[1].baton != "" || log[1].hasClose {
		t.Fatalf("unexpected BEGIN request: %+v", log[1])
	}
	if log[2].sql != "INSERT INTO menus (id) VALUES (?)" || log[2].baton != "baton-1" || log[2].path != "/sticky/v2/pipeline" || log[2].hasClose {
		t.Fatalf("unexpected tx INSERT request: %+v", log[2])
	}
	if log[3].sql != "COMMIT" || log[3].baton != "baton-2" || log[3].path != "/sticky/v2/pipeline" || !log[3].hasClose {
		t.Fatalf("unexpected tx COMMIT request: %+v", log[3])
	}
}

type mockHranaWSState struct {
	mu           sync.Mutex
	hellos       []string
	openStreams  int
	closeStreams int
	executedSQL  []string
	replIndices  []string
	namedArgs    [][]hranaNamedArg
	rejectAuth   bool
}

func newMockHranaWSServer(t *testing.T, state *mockHranaWSState) *httptest.Server {
	t.Helper()
	wsServer := websocket.Server{
		Handshake: func(cfg *websocket.Config, req *http.Request) error {
			if len(cfg.Protocol) > 0 {
				cfg.Protocol = []string{cfg.Protocol[0]}
			}
			return nil
		},
		Handler: func(ws *websocket.Conn) {
			defer ws.Close()
			for {
				var raw string
				if err := websocket.Message.Receive(ws, &raw); err != nil {
					return
				}
				var envelope struct {
					Type      string          `json:"type"`
					JWT       *string         `json:"jwt"`
					RequestID int32           `json:"request_id"`
					Request   json.RawMessage `json:"request"`
				}
				if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
					return
				}
				switch envelope.Type {
				case "hello":
					jwt := ""
					if envelope.JWT != nil {
						jwt = *envelope.JWT
					}
					state.mu.Lock()
					state.hellos = append(state.hellos, jwt)
					reject := state.rejectAuth
					state.mu.Unlock()
					if reject {
						_ = websocket.Message.Send(ws, `{"type":"hello_error","error":{"code":"UNAUTHORIZED","message":"invalid token"}}`)
						return
					}
					_ = websocket.Message.Send(ws, `{"type":"hello_ok"}`)

				case "request":
					var req hranaWSReqBody
					if err := json.Unmarshal(envelope.Request, &req); err != nil {
						return
					}
					switch req.Type {
					case "open_stream":
						state.mu.Lock()
						state.openStreams++
						state.mu.Unlock()
						resp, _ := json.Marshal(map[string]any{
							"type":       "response_ok",
							"request_id": envelope.RequestID,
							"response":   map[string]any{"type": "open_stream"},
						})
						_ = websocket.Message.Send(ws, string(resp))

					case "close_stream":
						state.mu.Lock()
						state.closeStreams++
						state.mu.Unlock()
						resp, _ := json.Marshal(map[string]any{
							"type":       "response_ok",
							"request_id": envelope.RequestID,
							"response":   map[string]any{"type": "close_stream"},
						})
						_ = websocket.Message.Send(ws, string(resp))

					case "execute":
						sqlStr := ""
						if req.Stmt != nil {
							sqlStr = req.Stmt.SQL
							state.mu.Lock()
							state.executedSQL = append(state.executedSQL, sqlStr)
							state.replIndices = append(state.replIndices, req.Stmt.ReplicationIndex)
							state.namedArgs = append(state.namedArgs, req.Stmt.NamedArgs)
							state.mu.Unlock()
						}
						result := map[string]any{
							"cols":               []any{},
							"rows":               []any{},
							"affected_row_count": 0,
						}
						switch {
						case strings.HasPrefix(sqlStr, "SELECT 1"):
							result["cols"] = []any{map[string]any{"name": "1"}}
							result["rows"] = []any{[]any{map[string]any{"type": "integer", "value": "1"}}}
						case strings.HasPrefix(sqlStr, "INSERT"):
							result["affected_row_count"] = 1
							result["last_insert_rowid"] = "101"
							result["replication_index"] = "15"
						case strings.HasPrefix(sqlStr, "SELECT title FROM posts"):
							result["cols"] = []any{map[string]any{"name": "title"}}
							result["rows"] = []any{[]any{map[string]any{"type": "text", "value": "WS Post"}}}
						}
						resp, _ := json.Marshal(map[string]any{
							"type":       "response_ok",
							"request_id": envelope.RequestID,
							"response": map[string]any{
								"type":   "execute",
								"result": result,
							},
						})
						_ = websocket.Message.Send(ws, string(resp))
					}
				}
			}
		},
	}
	return httptest.NewServer(wsServer)
}

func TestLibSQLHranaWebSocketDriver(t *testing.T) {
	state := &mockHranaWSState{}
	srv := newMockHranaWSServer(t, state)
	defer srv.Close()

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	database, err := Open(&core.Config{
		DBDriver:    "libsql",
		DBURL:       wsURL,
		DBAuthToken: "ws-secret",
	})
	if err != nil {
		t.Fatalf("open libsql ws: %v", err)
	}

	res, err := database.Exec(`INSERT INTO posts (id, title) VALUES (?, ?)`, "p1", "WS Post")
	if err != nil {
		t.Fatalf("ws exec: %v", err)
	}
	if lid, _ := res.LastInsertId(); lid != 101 {
		t.Fatalf("expected lastInsertId=101, got %d", lid)
	}

	var title string
	if err := database.QueryRow(`SELECT title FROM posts WHERE id = :id`, sql.Named("id", "p1")).Scan(&title); err != nil {
		t.Fatalf("ws queryrow: %v", err)
	}
	if title != "WS Post" {
		t.Fatalf("expected WS Post, got %q", title)
	}

	tx, err := database.Begin()
	if err != nil {
		t.Fatalf("ws begin: %v", err)
	}
	if _, err := tx.Exec(`UPDATE posts SET title = ? WHERE id = ?`, "Updated", "p1"); err != nil {
		t.Fatalf("ws tx exec: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("ws tx commit: %v", err)
	}

	if err := database.Close(); err != nil {
		t.Fatalf("ws close: %v", err)
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.hellos) != 1 || state.hellos[0] != "ws-secret" {
		t.Fatalf("expected single ws hello with jwt, got %v", state.hellos)
	}
	if state.openStreams != 1 || state.closeStreams != 1 {
		t.Fatalf("expected 1 open_stream and 1 close_stream, got open=%d close=%d", state.openStreams, state.closeStreams)
	}
	// executedSQL: [SELECT 1, INSERT, SELECT title..., BEGIN, UPDATE..., COMMIT]
	if len(state.executedSQL) != 6 {
		t.Fatalf("expected 6 ws statements, got %d: %v", len(state.executedSQL), state.executedSQL)
	}
	if state.replIndices[2] != "15" {
		t.Fatalf("expected replication_index=15 on read after insert, got %q", state.replIndices[2])
	}
	if len(state.namedArgs[2]) != 1 || state.namedArgs[2][0].Name != "id" {
		t.Fatalf("expected named arg id, got %+v", state.namedArgs[2])
	}
}

func TestLibSQLAutoTransportSelection(t *testing.T) {
	t.Run("prefers WebSocket when server supports Hrana WS", func(t *testing.T) {
		state := &mockHranaWSState{}
		srv := newMockHranaWSServer(t, state)
		defer srv.Close()

		libsqlURL := "libsql://" + strings.TrimPrefix(srv.URL, "http://") + "?tls=0"
		database, err := Open(&core.Config{
			DBDriver:    "libsql",
			DBURL:       libsqlURL,
			DBAuthToken: "auto-ws-tok",
		})
		if err != nil {
			t.Fatalf("open auto ws: %v", err)
		}
		defer database.Close()

		state.mu.Lock()
		defer state.mu.Unlock()
		if len(state.hellos) != 1 || state.openStreams != 1 {
			t.Fatalf("expected libsql:// to connect via WebSocket, got hellos=%v openStreams=%d", state.hellos, state.openStreams)
		}
	})

	t.Run("falls back to HTTP and caches mode for HTTP-only server (Bunny-style)", func(t *testing.T) {
		var wsAttempts atomic.Int32
		var httpHits atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
				wsAttempts.Add(1)
				http.NotFound(w, r)
				return
			}
			if r.URL.Path != "/v2/pipeline" {
				http.NotFound(w, r)
				return
			}
			httpHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[{"type":"ok","response":{"type":"execute","result":{"cols":[{"name":"1"}],"rows":[[{"type":"integer","value":"1"}]]}}},{"type":"ok","response":{"type":"close"}}]}`))
		}))
		defer srv.Close()

		libsqlURL := "libsql://" + strings.TrimPrefix(srv.URL, "http://") + "?tls=0"
		db1, err := Open(&core.Config{
			DBDriver:    "libsql",
			DBURL:       libsqlURL,
			DBAuthToken: "bunny-tok",
		})
		if err != nil {
			t.Fatalf("open auto http fallback: %v", err)
		}
		_ = db1.Close()

		// Second Open must use cached HTTP mode without attempting WebSocket again.
		db2, err := Open(&core.Config{
			DBDriver:    "libsql",
			DBURL:       libsqlURL,
			DBAuthToken: "bunny-tok",
		})
		if err != nil {
			t.Fatalf("reopen auto http cached: %v", err)
		}
		_ = db2.Close()

		if got := wsAttempts.Load(); got != 1 {
			t.Fatalf("expected exactly 1 WS probe before caching HTTP fallback, got %d", got)
		}
		if got := httpHits.Load(); got != 2 {
			t.Fatalf("expected 2 HTTP pipeline calls, got %d", got)
		}
	})

	t.Run("does not fall back to HTTP on WebSocket hello_error auth failure", func(t *testing.T) {
		state := &mockHranaWSState{rejectAuth: true}
		srv := newMockHranaWSServer(t, state)
		defer srv.Close()

		libsqlURL := "libsql://" + strings.TrimPrefix(srv.URL, "http://") + "?tls=0"
		_, err := Open(&core.Config{
			DBDriver:    "libsql",
			DBURL:       libsqlURL,
			DBAuthToken: "bad-token",
		})
		if err == nil || !strings.Contains(err.Error(), "UNAUTHORIZED") {
			t.Fatalf("expected UNAUTHORIZED auth error, got %v", err)
		}
	})
}
