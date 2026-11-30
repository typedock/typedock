package db

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func init() {
	sql.Register("libsql", &libsqlDriver{})
}

// libsqlDriver is a lightweight pure-Go database/sql/driver speaking
// Turso / libSQL Hrana v2 HTTP Pipeline (/v2/pipeline) with zero CGO.
type libsqlDriver struct{}

func (d *libsqlDriver) Open(dsn string) (driver.Conn, error) {
	endpoint, token, err := parseLibSQLDSN(dsn)
	if err != nil {
		return nil, err
	}
	return &libsqlConn{
		endpoint: endpoint,
		token:    token,
		client: &http.Client{
			Timeout: 15 * time.Second,
		},
	}, nil
}

func parseLibSQLDSN(dsn string) (endpoint, token string, err error) {
	raw := strings.TrimSpace(dsn)
	if raw == "" {
		return "", "", errors.New("libsql DSN is empty")
	}
	if strings.HasPrefix(raw, "libsql://") {
		raw = "https://" + strings.TrimPrefix(raw, "libsql://")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", fmt.Errorf("invalid libsql DSN: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", fmt.Errorf("unsupported libsql scheme %q", u.Scheme)
	}
	q := u.Query()
	token = q.Get("authToken")
	if token == "" {
		token = q.Get("token")
	}
	q.Del("authToken")
	q.Del("token")
	u.RawQuery = q.Encode()
	base := strings.TrimRight(u.String(), "/")
	if !strings.HasSuffix(base, "/v2/pipeline") {
		base += "/v2/pipeline"
	}
	return base, token, nil
}

type libsqlConn struct {
	endpoint string
	token    string
	client   *http.Client
}

func (c *libsqlConn) Prepare(query string) (driver.Stmt, error) {
	return &libsqlStmt{conn: c, query: query}, nil
}

func (c *libsqlConn) Close() error { return nil }

func (c *libsqlConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *libsqlConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	// Hrana HTTP pipeline executes statements individually; return a lightweight Tx wrapper.
	return &libsqlTx{conn: c}, nil
}

func (c *libsqlConn) Ping(ctx context.Context) error {
	_, err := c.execPipeline(ctx, "SELECT 1", nil)
	return err
}

func (c *libsqlConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	res, err := c.execPipeline(ctx, query, args)
	if err != nil {
		return nil, err
	}
	var lastID int64
	if res.LastInsertRowid != nil {
		lastID, _ = strconv.ParseInt(*res.LastInsertRowid, 10, 64)
	}
	return &libsqlResult{lastID: lastID, affected: res.AffectedRowCount}, nil
}

func (c *libsqlConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	res, err := c.execPipeline(ctx, query, args)
	if err != nil {
		return nil, err
	}
	cols := make([]string, len(res.Cols))
	for i, col := range res.Cols {
		cols[i] = col.Name
	}
	return &libsqlRows{cols: cols, rows: res.Rows}, nil
}

// Hrana v2 JSON structs
type hranaPipelineReq struct {
	Requests []hranaRequest `json:"requests"`
}

type hranaRequest struct {
	Type string     `json:"type"`
	Stmt *hranaStmt `json:"stmt,omitempty"`
}

type hranaStmt struct {
	SQL  string       `json:"sql"`
	Args []hranaValue `json:"args,omitempty"`
}

type hranaValue struct {
	Type   string  `json:"type"`
	Value  any     `json:"value,omitempty"`
	Base64 string  `json:"base64,omitempty"`
}

type hranaPipelineResp struct {
	Results []struct {
		Type     string `json:"type"`
		Response *struct {
			Type   string           `json:"type"`
			Result *hranaExecResult `json:"result"`
		} `json:"response"`
		Error *struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	} `json:"results"`
}

type hranaExecResult struct {
	Cols []struct {
		Name string `json:"name"`
	} `json:"cols"`
	Rows             [][]hranaRespValue `json:"rows"`
	AffectedRowCount int64              `json:"affected_row_count"`
	LastInsertRowid  *string            `json:"last_insert_rowid"`
}

type hranaRespValue struct {
	Type   string          `json:"type"`
	Value  json.RawMessage `json:"value"`
	Base64 string          `json:"base64"`
}

func toHranaValue(v driver.Value) hranaValue {
	switch val := v.(type) {
	case nil:
		return hranaValue{Type: "null"}
	case int64:
		return hranaValue{Type: "integer", Value: strconv.FormatInt(val, 10)}
	case float64:
		return hranaValue{Type: "float", Value: val}
	case bool:
		if val {
			return hranaValue{Type: "integer", Value: "1"}
		}
		return hranaValue{Type: "integer", Value: "0"}
	case string:
		return hranaValue{Type: "text", Value: val}
	case []byte:
		return hranaValue{Type: "blob", Base64: base64.StdEncoding.EncodeToString(val)}
	case time.Time:
		return hranaValue{Type: "text", Value: val.UTC().Format(time.RFC3339)}
	default:
		return hranaValue{Type: "text", Value: fmt.Sprint(val)}
	}
}

func fromHranaValue(v hranaRespValue) (driver.Value, error) {
	switch v.Type {
	case "null", "":
		return nil, nil
	case "integer":
		var s string
		if err := json.Unmarshal(v.Value, &s); err == nil {
			return strconv.ParseInt(s, 10, 64)
		}
		var n int64
		if err := json.Unmarshal(v.Value, &n); err != nil {
			return nil, err
		}
		return n, nil
	case "float":
		var f float64
		if err := json.Unmarshal(v.Value, &f); err != nil {
			return nil, err
		}
		return f, nil
	case "text":
		var s string
		if err := json.Unmarshal(v.Value, &s); err != nil {
			return nil, err
		}
		return s, nil
	case "blob":
		return base64.StdEncoding.DecodeString(v.Base64)
	default:
		return string(v.Value), nil
	}
}

func (c *libsqlConn) execPipeline(ctx context.Context, query string, args []driver.NamedValue) (*hranaExecResult, error) {
	hArgs := make([]hranaValue, 0, len(args))
	for _, a := range args {
		hArgs = append(hArgs, toHranaValue(a.Value))
	}
	payload := hranaPipelineReq{
		Requests: []hranaRequest{
			{Type: "execute", Stmt: &hranaStmt{SQL: query, Args: hArgs}},
			{Type: "close"},
		},
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("libsql HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var pResp hranaPipelineResp
	if err := json.Unmarshal(respBytes, &pResp); err != nil {
		return nil, fmt.Errorf("decode libsql response: %w", err)
	}
	if len(pResp.Results) == 0 {
		return nil, errors.New("empty libsql pipeline response")
	}
	first := pResp.Results[0]
	if first.Type == "error" && first.Error != nil {
		return nil, fmt.Errorf("libsql error (%s): %s", first.Error.Code, first.Error.Message)
	}
	if first.Response == nil || first.Response.Result == nil {
		return &hranaExecResult{}, nil
	}
	return first.Response.Result, nil
}

type libsqlStmt struct {
	conn  *libsqlConn
	query string
}

func (s *libsqlStmt) Close() error  { return nil }
func (s *libsqlStmt) NumInput() int { return -1 }
func (s *libsqlStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.conn.ExecContext(context.Background(), s.query, valuesToNamed(args))
}
func (s *libsqlStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.conn.QueryContext(context.Background(), s.query, valuesToNamed(args))
}

func valuesToNamed(vals []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(vals))
	for i, v := range vals {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

type libsqlTx struct{ conn *libsqlConn }

func (t *libsqlTx) Commit() error   { return nil }
func (t *libsqlTx) Rollback() error { return nil }

type libsqlResult struct {
	lastID   int64
	affected int64
}

func (r *libsqlResult) LastInsertId() (int64, error) { return r.lastID, nil }
func (r *libsqlResult) RowsAffected() (int64, error) { return r.affected, nil }

type libsqlRows struct {
	cols []string
	rows [][]hranaRespValue
	idx  int
}

func (r *libsqlRows) Columns() []string { return r.cols }
func (r *libsqlRows) Close() error      { return nil }
func (r *libsqlRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	row := r.rows[r.idx]
	r.idx++
	for i := range dest {
		if i >= len(row) {
			dest[i] = nil
			continue
		}
		v, err := fromHranaValue(row[i])
		if err != nil {
			return err
		}
		dest[i] = v
	}
	return nil
}
