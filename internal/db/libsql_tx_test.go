package db

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"golang.org/x/net/websocket"

	"github.com/typedock/typedock/internal/core"
)

func TestLibSQLWSTxCommitFailureRollsBackAndDiscardsConn(t *testing.T) {
	var mu sync.Mutex
	openStreams := 0
	closeStreams := 0
	var executedSQL []string

	wsSrv := websocket.Server{
		Handshake: func(cfg *websocket.Config, _ *http.Request) error {
			cfg.Protocol = []string{"hrana3"}
			return nil
		},
		Handler: func(ws *websocket.Conn) {
			defer ws.Close()
			for {
				var raw string
				if err := websocket.Message.Receive(ws, &raw); err != nil {
					return
				}
				var env struct {
					Type      string          `json:"type"`
					RequestID int32           `json:"request_id"`
					Request   json.RawMessage `json:"request"`
				}
				if err := json.Unmarshal([]byte(raw), &env); err != nil {
					return
				}
				if env.Type == "hello" {
					_ = websocket.Message.Send(ws, `{"type":"hello_ok"}`)
					continue
				}
				if env.Type != "request" {
					continue
				}
				var req hranaWSReqBody
				if err := json.Unmarshal(env.Request, &req); err != nil {
					return
				}
				switch req.Type {
				case "open_stream":
					mu.Lock()
					openStreams++
					mu.Unlock()
					resp, _ := json.Marshal(map[string]any{
						"type":       "response_ok",
						"request_id": env.RequestID,
						"response":   map[string]any{"type": "open_stream"},
					})
					_ = websocket.Message.Send(ws, string(resp))
				case "close_stream":
					mu.Lock()
					closeStreams++
					mu.Unlock()
					resp, _ := json.Marshal(map[string]any{
						"type":       "response_ok",
						"request_id": env.RequestID,
						"response":   map[string]any{"type": "close_stream"},
					})
					_ = websocket.Message.Send(ws, string(resp))
				case "execute":
					sqlStr := ""
					if req.Stmt != nil {
						sqlStr = req.Stmt.SQL
					}
					mu.Lock()
					executedSQL = append(executedSQL, sqlStr)
					mu.Unlock()

					if sqlStr == "COMMIT" {
						resp, _ := json.Marshal(map[string]any{
							"type":       "response_error",
							"request_id": env.RequestID,
							"error": map[string]any{
								"code":    "SQLITE_CONSTRAINT",
								"message": "FOREIGN KEY constraint failed",
							},
						})
						_ = websocket.Message.Send(ws, string(resp))
						continue
					}

					result := map[string]any{
						"cols":               []any{},
						"rows":               []any{},
						"affected_row_count": 0,
					}
					if sqlStr == "SELECT 1" {
						result["cols"] = []any{map[string]any{"name": "1"}}
						result["rows"] = []any{[]any{map[string]any{"type": "integer", "value": "1"}}}
					}
					resp, _ := json.Marshal(map[string]any{
						"type":       "response_ok",
						"request_id": env.RequestID,
						"response":   map[string]any{"type": "execute", "result": result},
					})
					_ = websocket.Message.Send(ws, string(resp))
				}
			}
		},
	}

	srv := httptest.NewServer(wsSrv)
	defer srv.Close()

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	database, err := Open(&core.Config{
		DBDriver:    "libsql",
		DBURL:       wsURL,
		DBAuthToken: "commit-fail-tok",
	})
	if err != nil {
		t.Fatalf("open ws libsql: %v", err)
	}
	defer database.Close()
	database.sqlDB.SetMaxOpenConns(1)
	database.sqlDB.SetMaxIdleConns(1)

	tx, err := database.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO items (id) VALUES ('bad-fk')`); err != nil {
		t.Fatalf("tx.Exec: %v", err)
	}
	if err := tx.Commit(); err == nil || !strings.Contains(err.Error(), "SQLITE_CONSTRAINT") {
		t.Fatalf("expected SQLITE_CONSTRAINT commit error, got %v", err)
	}

	// Next statement must NOT reuse the tainted connection/stream from the failed COMMIT.
	if _, err := database.Exec(`INSERT INTO items (id) VALUES ('clean')`); err != nil {
		t.Fatalf("subsequent Exec after failed commit: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	sawRollback := false
	for _, s := range executedSQL {
		if s == "ROLLBACK" {
			sawRollback = true
			break
		}
	}
	if !sawRollback {
		t.Fatalf("expected best-effort ROLLBACK after COMMIT failure, executedSQL=%v", executedSQL)
	}
	if openStreams != 2 {
		t.Fatalf("expected failed-commit connection to be discarded and a fresh stream opened (openStreams=2), got %d (closeStreams=%d)", openStreams, closeStreams)
	}
}

func TestLibSQLWSTxMidTransactionDisconnectRefusesAutocommit(t *testing.T) {
	var mu sync.Mutex
	openStreams := 0
	var executedSQL []string

	wsSrv := websocket.Server{
		Handshake: func(cfg *websocket.Config, _ *http.Request) error {
			cfg.Protocol = []string{"hrana3"}
			return nil
		},
		Handler: func(ws *websocket.Conn) {
			defer ws.Close()
			for {
				var raw string
				if err := websocket.Message.Receive(ws, &raw); err != nil {
					return
				}
				var env struct {
					Type      string          `json:"type"`
					RequestID int32           `json:"request_id"`
					Request   json.RawMessage `json:"request"`
				}
				if err := json.Unmarshal([]byte(raw), &env); err != nil {
					return
				}
				if env.Type == "hello" {
					_ = websocket.Message.Send(ws, `{"type":"hello_ok"}`)
					continue
				}
				if env.Type != "request" {
					continue
				}
				var req hranaWSReqBody
				if err := json.Unmarshal(env.Request, &req); err != nil {
					return
				}
				switch req.Type {
				case "open_stream":
					mu.Lock()
					openStreams++
					mu.Unlock()
					resp, _ := json.Marshal(map[string]any{
						"type":       "response_ok",
						"request_id": env.RequestID,
						"response":   map[string]any{"type": "open_stream"},
					})
					_ = websocket.Message.Send(ws, string(resp))
				case "close_stream":
					resp, _ := json.Marshal(map[string]any{
						"type":       "response_ok",
						"request_id": env.RequestID,
						"response":   map[string]any{"type": "close_stream"},
					})
					_ = websocket.Message.Send(ws, string(resp))
				case "execute":
					sqlStr := ""
					if req.Stmt != nil {
						sqlStr = req.Stmt.SQL
					}
					mu.Lock()
					executedSQL = append(executedSQL, sqlStr)
					mu.Unlock()

					// Drop the WebSocket abruptly mid-transaction on stmt1.
					if sqlStr == "INSERT INTO items (id) VALUES ('drop-here')" {
						_ = ws.Close()
						return
					}

					result := map[string]any{
						"cols":               []any{},
						"rows":               []any{},
						"affected_row_count": 0,
					}
					if sqlStr == "SELECT 1" {
						result["cols"] = []any{map[string]any{"name": "1"}}
						result["rows"] = []any{[]any{map[string]any{"type": "integer", "value": "1"}}}
					}
					resp, _ := json.Marshal(map[string]any{
						"type":       "response_ok",
						"request_id": env.RequestID,
						"response":   map[string]any{"type": "execute", "result": result},
					})
					_ = websocket.Message.Send(ws, string(resp))
				}
			}
		},
	}

	srv := httptest.NewServer(wsSrv)
	defer srv.Close()

	wsURL := "ws://" + strings.TrimPrefix(srv.URL, "http://")
	database, err := Open(&core.Config{
		DBDriver:    "libsql",
		DBURL:       wsURL,
		DBAuthToken: "mid-tx-drop-tok",
	})
	if err != nil {
		t.Fatalf("open ws libsql: %v", err)
	}
	defer database.Close()
	database.sqlDB.SetMaxOpenConns(1)
	database.sqlDB.SetMaxIdleConns(1)

	tx, err := database.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	// Trigger abrupt WS disconnect mid-transaction
	if _, err := tx.Exec(`INSERT INTO items (id) VALUES ('drop-here')`); err == nil {
		t.Fatal("expected error when WebSocket dropped mid-transaction")
	}
	// A subsequent statement on the same sql.Tx MUST fail and MUST NOT reconnect
	// and execute in autocommit mode outside BEGIN.
	if _, err := tx.Exec(`INSERT INTO items (id) VALUES ('must-not-run')`); err == nil {
		t.Fatal("expected error for subsequent Exec on broken transaction")
	}
	if err := tx.Commit(); err == nil {
		t.Fatal("expected Commit to fail after WebSocket dropped mid-transaction")
	}

	mu.Lock()
	for _, s := range executedSQL {
		if s == "INSERT INTO items (id) VALUES ('must-not-run')" {
			mu.Unlock()
			t.Fatalf("statement executed on a reconnected stream outside transaction! executedSQL=%v", executedSQL)
		}
	}
	if openStreams != 1 {
		got := openStreams
		mu.Unlock()
		t.Fatalf("expected no reconnect during broken transaction (openStreams=1), got %d", got)
	}
	mu.Unlock()

	// After the broken transaction ends, the pool must discard the dead conn and
	// open a fresh stream for the next regular query.
	if _, err := database.Exec(`INSERT INTO items (id) VALUES ('after-recovery')`); err != nil {
		t.Fatalf("Exec after broken tx recovery: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if openStreams != 2 {
		t.Fatalf("expected fresh stream opened for post-tx recovery (openStreams=2), got %d", openStreams)
	}
}
