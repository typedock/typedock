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
	"sync"
	"sync/atomic"
	"time"
)

func init() {
	sql.Register("libsql", &libsqlDriver{})
}

type libsqlTransportMode uint8

const (
	libsqlModeAuto libsqlTransportMode = iota
	libsqlModeWS
	libsqlModeHTTP
)

var (
	libsqlHTTPClient = &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			ForceAttemptHTTP2:     true,
		},
	}

	// libsqlReplicationIndices tracks the highest observed replication_index per
	// normalized endpoint so subsequent reads on any pooled/reopened connection
	// wait for replicas to catch up (read-your-writes consistency).
	libsqlReplicationIndices sync.Map // map[string]*atomic.Uint64

	// libsqlTransportCache remembers whether an auto (libsql://) endpoint speaks
	// Hrana over WebSocket or requires HTTP fallback (e.g. Bunny Database).
	libsqlTransportCache sync.Map // map[string]libsqlTransportMode
)

func replicationTrackerFor(endpoint string) *atomic.Uint64 {
	if v, ok := libsqlReplicationIndices.Load(endpoint); ok {
		return v.(*atomic.Uint64)
	}
	fresh := &atomic.Uint64{}
	actual, _ := libsqlReplicationIndices.LoadOrStore(endpoint, fresh)
	return actual.(*atomic.Uint64)
}

func updateReplicationIndex(tracker *atomic.Uint64, raw json.RawMessage) {
	if tracker == nil || len(raw) == 0 || string(raw) == "null" {
		return
	}
	var idx uint64
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
		if err != nil || n == 0 {
			return
		}
		idx = n
	} else {
		var n uint64
		if err := json.Unmarshal(raw, &n); err != nil || n == 0 {
			return
		}
		idx = n
	}
	for {
		cur := tracker.Load()
		if idx <= cur {
			return
		}
		if tracker.CompareAndSwap(cur, idx) {
			return
		}
	}
}

type libsqlTarget struct {
	mode         libsqlTransportMode
	httpEndpoint string
	wsEndpoint   string
	origin       string
	endpointKey  string
	token        string
}

// libsqlDriver is a pure-Go database/sql/driver speaking Turso / Bunny / libSQL
// Hrana over WebSocket (hrana3/hrana2) and Hrana v2 HTTP Pipeline (/v2/pipeline)
// with zero CGO.
type libsqlDriver struct{}

func (d *libsqlDriver) Open(dsn string) (driver.Conn, error) {
	target, err := parseLibSQLDSN(dsn)
	if err != nil {
		return nil, err
	}
	return &libsqlConn{
		target:  target,
		client:  libsqlHTTPClient,
		replIdx: replicationTrackerFor(target.endpointKey),
		useHTTP: target.mode == libsqlModeHTTP,
	}, nil
}

func normalizePipelineURL(raw string) string {
	base := strings.TrimRight(raw, "/")
	if !strings.HasSuffix(base, "/v2/pipeline") {
		base += "/v2/pipeline"
	}
	return base
}

func normalizeWSPath(p string) string {
	p = strings.TrimSuffix(strings.TrimRight(p, "/"), "/v2/pipeline")
	if p == "" {
		return "/"
	}
	return p
}

func parseLibSQLDSN(dsn string) (libsqlTarget, error) {
	raw := strings.TrimSpace(dsn)
	if raw == "" {
		return libsqlTarget{}, errors.New("libsql DSN is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return libsqlTarget{}, fmt.Errorf("invalid libsql DSN: %w", err)
	}

	q := u.Query()
	token := q.Get("authToken")
	if token == "" {
		token = q.Get("token")
	}
	tlsParam := strings.ToLower(strings.TrimSpace(q.Get("tls")))
	q.Del("authToken")
	q.Del("token")
	q.Del("tls")
	u.RawQuery = q.Encode()

	scheme := strings.ToLower(u.Scheme)
	var target libsqlTarget
	target.token = token

	switch scheme {
	case "libsql":
		target.mode = libsqlModeAuto
		insecure := tlsParam == "0" || tlsParam == "false"
		httpScheme, wsScheme := "https", "wss"
		if insecure {
			httpScheme, wsScheme = "http", "ws"
		}
		httpURL := *u
		httpURL.Scheme = httpScheme
		target.httpEndpoint = normalizePipelineURL(httpURL.String())

		wsURL := *u
		wsURL.Scheme = wsScheme
		wsURL.Path = normalizeWSPath(wsURL.Path)
		target.wsEndpoint = wsURL.String()
		target.origin = fmt.Sprintf("%s://%s", httpScheme, u.Host)
		target.endpointKey = target.httpEndpoint

	case "wss", "ws":
		target.mode = libsqlModeWS
		originScheme := "https"
		if scheme == "ws" {
			originScheme = "http"
		}
		wsURL := *u
		wsURL.Path = normalizeWSPath(wsURL.Path)
		target.wsEndpoint = wsURL.String()
		target.origin = fmt.Sprintf("%s://%s", originScheme, u.Host)
		target.endpointKey = target.wsEndpoint

	case "https", "http":
		target.mode = libsqlModeHTTP
		target.httpEndpoint = normalizePipelineURL(u.String())
		target.endpointKey = target.httpEndpoint

	default:
		return libsqlTarget{}, fmt.Errorf("unsupported libsql scheme %q", u.Scheme)
	}

	return target, nil
}

type libsqlConn struct {
	target           libsqlTarget
	client           *http.Client
	replIdx          *atomic.Uint64
	ws               *hranaWSClient
	useHTTP          bool
	pendingHTTPCache bool
	inTx             bool
	bad              bool
	httpBaton        string
	httpStreamURL    string
}

func (c *libsqlConn) IsValid() bool {
	if c.bad || c.inTx {
		return false
	}
	if c.ws != nil && c.ws.broken {
		return false
	}
	return true
}

func (c *libsqlConn) ResetSession(ctx context.Context) error {
	if !c.IsValid() {
		return driver.ErrBadConn
	}
	return nil
}

func (c *libsqlConn) Prepare(query string) (driver.Stmt, error) {
	return &libsqlStmt{conn: c, query: query}, nil
}

func (c *libsqlConn) Close() error {
	c.inTx = false
	c.bad = true
	c.httpBaton = ""
	c.httpStreamURL = ""
	if c.ws != nil {
		err := c.ws.close()
		c.ws = nil
		return err
	}
	return nil
}

func (c *libsqlConn) ensureTransport(ctx context.Context) error {
	// Never dial a fresh stream or switch transports while a transaction is active;
	// doing so would silently execute subsequent SQL in autocommit mode outside BEGIN.
	if c.inTx {
		if c.useHTTP {
			if c.httpBaton == "" {
				c.bad = true
				return errors.New("libsql HTTP transaction stream lost")
			}
			return nil
		}
		if c.ws == nil || c.ws.broken {
			c.bad = true
			return errors.New("libsql WebSocket connection lost during active transaction")
		}
		return nil
	}
	if c.bad {
		return driver.ErrBadConn
	}
	if c.ws != nil && !c.ws.broken {
		return nil
	}
	if c.useHTTP {
		return nil
	}

	switch c.target.mode {
	case libsqlModeHTTP:
		c.useHTTP = true
		return nil

	case libsqlModeWS:
		ws, err := dialHranaWS(ctx, c.target, c.replIdx)
		if err != nil {
			return err
		}
		c.ws = ws
		return nil

	case libsqlModeAuto:
		var cachedMode libsqlTransportMode
		hasCached := false
		if v, ok := libsqlTransportCache.Load(c.target.endpointKey); ok {
			cachedMode = v.(libsqlTransportMode)
			hasCached = true
		}
		if hasCached && cachedMode == libsqlModeHTTP {
			c.useHTTP = true
			return nil
		}

		ws, err := dialHranaWS(ctx, c.target, c.replIdx)
		if err == nil {
			libsqlTransportCache.Store(c.target.endpointKey, libsqlModeWS)
			c.ws = ws
			return nil
		}

		var authErr *hranaAuthError
		if errors.As(err, &authErr) {
			return err
		}

		var upgradeErr *hranaWSUpgradeError
		if errors.As(err, &upgradeErr) {
			libsqlTransportCache.Store(c.target.endpointKey, libsqlModeHTTP)
			c.useHTTP = true
			return nil
		}

		// If WebSocket was not previously proven to work for this endpoint, try
		// HTTP as a fallback and only cache HTTP if the HTTP request succeeds.
		if !hasCached {
			c.useHTTP = true
			c.pendingHTTPCache = true
			return nil
		}
		return err
	}

	return nil
}

func (c *libsqlConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *libsqlConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.ensureTransport(ctx); err != nil {
		return nil, err
	}
	stmt := c.buildStmt("BEGIN", nil, false)
	if !c.useHTTP && c.ws != nil {
		if _, err := c.execWS(ctx, stmt); err != nil {
			return nil, err
		}
		c.inTx = true
		return &libsqlTx{conn: c}, nil
	}

	// Open an interactive Hrana HTTP stream via baton (without closing).
	if _, err := c.execHTTP(ctx, stmt, false); err != nil {
		return nil, err
	}
	if c.httpBaton == "" {
		// Server did not return a baton (stateless HTTP mode); fall back to
		// non-transactional execution so Commit/Rollback stay harmless no-ops.
		return &libsqlTx{conn: c, stateless: true}, nil
	}
	c.inTx = true
	return &libsqlTx{conn: c}, nil
}

func (c *libsqlConn) Ping(ctx context.Context) error {
	_, err := c.execStmt(ctx, "SELECT 1", nil, true)
	return err
}

func (c *libsqlConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	res, err := c.execStmt(ctx, query, args, false)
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
	res, err := c.execStmt(ctx, query, args, true)
	if err != nil {
		return nil, err
	}
	cols := make([]string, len(res.Cols))
	for i, col := range res.Cols {
		cols[i] = col.Name
	}
	return &libsqlRows{cols: cols, rows: res.Rows}, nil
}

func (c *libsqlConn) buildStmt(query string, args []driver.NamedValue, wantRows bool) *hranaStmt {
	stmt := &hranaStmt{
		SQL:      query,
		WantRows: &wantRows,
	}
	for _, a := range args {
		hv := toHranaValue(a.Value)
		if a.Name != "" {
			stmt.NamedArgs = append(stmt.NamedArgs, hranaNamedArg{Name: a.Name, Value: hv})
		} else {
			stmt.Args = append(stmt.Args, hv)
		}
	}
	if c.replIdx != nil {
		if idx := c.replIdx.Load(); idx > 0 {
			stmt.ReplicationIndex = strconv.FormatUint(idx, 10)
		}
	}
	return stmt
}

func (c *libsqlConn) execStmt(ctx context.Context, query string, args []driver.NamedValue, wantRows bool) (*hranaExecResult, error) {
	if err := c.ensureTransport(ctx); err != nil {
		return nil, err
	}
	stmt := c.buildStmt(query, args, wantRows)
	if !c.useHTTP && c.ws != nil {
		return c.execWS(ctx, stmt)
	}
	closeStream := !c.inTx
	return c.execHTTP(ctx, stmt, closeStream)
}

func (c *libsqlConn) execWS(ctx context.Context, stmt *hranaStmt) (*hranaExecResult, error) {
	res, err := c.ws.exec(ctx, stmt)
	if err != nil {
		var sendErr *hranaWSSendError
		if !c.inTx && errors.As(err, &sendErr) {
			return nil, driver.ErrBadConn
		}
		return nil, err
	}
	return res, nil
}

// Hrana v2/v3 JSON structs
type hranaPipelineReq struct {
	Baton    *string        `json:"baton,omitempty"`
	Requests []hranaRequest `json:"requests"`
}

type hranaRequest struct {
	Type string     `json:"type"`
	Stmt *hranaStmt `json:"stmt,omitempty"`
}

type hranaNamedArg struct {
	Name  string     `json:"name"`
	Value hranaValue `json:"value"`
}

type hranaStmt struct {
	SQL              string          `json:"sql"`
	Args             []hranaValue    `json:"args,omitempty"`
	NamedArgs        []hranaNamedArg `json:"named_args,omitempty"`
	WantRows         *bool           `json:"want_rows,omitempty"`
	ReplicationIndex string          `json:"replication_index,omitempty"`
}

type hranaValue struct {
	Type   string `json:"type"`
	Value  any    `json:"value,omitempty"`
	Base64 string `json:"base64,omitempty"`
}

type hranaPipelineResp struct {
	Baton   *string `json:"baton"`
	BaseURL *string `json:"base_url"`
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
	ReplicationIndex json.RawMessage    `json:"replication_index"`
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
		if b, err := base64.StdEncoding.DecodeString(v.Base64); err == nil {
			return b, nil
		}
		return base64.RawStdEncoding.DecodeString(v.Base64)
	default:
		return string(v.Value), nil
	}
}

func (c *libsqlConn) execHTTP(ctx context.Context, stmt *hranaStmt, closeStream bool) (*hranaExecResult, error) {
	reqs := make([]hranaRequest, 0, 2)
	reqs = append(reqs, hranaRequest{Type: "execute", Stmt: stmt})
	if closeStream {
		reqs = append(reqs, hranaRequest{Type: "close"})
	}
	payload := hranaPipelineReq{Requests: reqs}
	if c.httpBaton != "" {
		b := c.httpBaton
		payload.Baton = &b
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	endpoint := c.target.httpEndpoint
	if c.httpStreamURL != "" {
		endpoint = c.httpStreamURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.target.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.target.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.resetHTTPStream()
		return nil, err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		c.resetHTTPStream()
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.resetHTTPStream()
		return nil, fmt.Errorf("libsql HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var pResp hranaPipelineResp
	if err := json.Unmarshal(respBytes, &pResp); err != nil {
		c.resetHTTPStream()
		return nil, fmt.Errorf("decode libsql response: %w", err)
	}

	if c.pendingHTTPCache {
		libsqlTransportCache.Store(c.target.endpointKey, libsqlModeHTTP)
		c.pendingHTTPCache = false
	}

	if closeStream {
		c.resetHTTPStream()
	} else {
		if pResp.Baton != nil && *pResp.Baton != "" {
			c.httpBaton = *pResp.Baton
		} else {
			c.httpBaton = ""
		}
		if pResp.BaseURL != nil && strings.TrimSpace(*pResp.BaseURL) != "" {
			if validated, err := validateLibSQLBaseURL(c.target.httpEndpoint, strings.TrimSpace(*pResp.BaseURL)); err == nil {
				c.httpStreamURL = normalizePipelineURL(validated)
			} else {
				c.resetHTTPStream()
				return nil, err
			}
		}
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
	updateReplicationIndex(c.replIdx, first.Response.Result.ReplicationIndex)
	return first.Response.Result, nil
}

func (c *libsqlConn) resetHTTPStream() {
	c.httpBaton = ""
	c.httpStreamURL = ""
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

type libsqlTx struct {
	conn      *libsqlConn
	stateless bool
	done      bool
}

func (t *libsqlTx) Commit() error {
	return t.finish("COMMIT")
}

func (t *libsqlTx) Rollback() error {
	return t.finish("ROLLBACK")
}

func (t *libsqlTx) finish(sqlStmt string) error {
	if t.done {
		return nil
	}
	t.done = true
	if t.stateless {
		return nil
	}
	defer func() {
		t.conn.inTx = false
		t.conn.resetHTTPStream()
	}()
	ctx := context.Background()
	stmt := t.conn.buildStmt(sqlStmt, nil, false)
	if !t.conn.useHTTP {
		if t.conn.ws == nil || t.conn.ws.broken {
			t.conn.bad = true
			if sqlStmt == "ROLLBACK" {
				return nil
			}
			return errors.New("libsql WebSocket connection lost before commit")
		}
		if _, err := t.conn.execWS(ctx, stmt); err != nil {
			// On COMMIT failure (e.g. deferred constraint violation or SQLITE_BUSY),
			// SQLite may leave the transaction open on the stream. Attempt a best-effort
			// ROLLBACK and taint the connection so database/sql discards it from the pool.
			if sqlStmt == "COMMIT" && t.conn.ws != nil && !t.conn.ws.broken {
				_, _ = t.conn.execWS(ctx, t.conn.buildStmt("ROLLBACK", nil, false))
			}
			t.conn.bad = true
			return err
		}
		return nil
	}
	if t.conn.httpBaton == "" {
		t.conn.bad = true
		if sqlStmt == "ROLLBACK" {
			return nil
		}
		return errors.New("libsql HTTP transaction stream expired before commit")
	}
	if _, err := t.conn.execHTTP(ctx, stmt, true); err != nil {
		t.conn.bad = true
		return err
	}
	return nil
}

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

// validateLibSQLBaseURL ensures a Hrana server-supplied base_url stays on the configured
// endpoint's host (or a subdomain of it) and never downgrades HTTPS to HTTP, preventing
// Bearer auth token exfiltration to an attacker-controlled host.
func validateLibSQLBaseURL(configuredEndpoint, rawBaseURL string) (string, error) {
	orig, err := url.Parse(configuredEndpoint)
	if err != nil || orig.Hostname() == "" {
		return "", errors.New("invalid configured libsql endpoint")
	}
	cand, err := url.Parse(rawBaseURL)
	if err != nil || cand.Hostname() == "" || cand.User != nil {
		return "", fmt.Errorf("invalid libsql base_url %q", rawBaseURL)
	}
	origScheme := strings.ToLower(orig.Scheme)
	candScheme := strings.ToLower(cand.Scheme)
	if candScheme != "https" && candScheme != "http" {
		return "", fmt.Errorf("unsupported libsql base_url scheme %q", cand.Scheme)
	}
	if origScheme == "https" && candScheme != "https" {
		return "", errors.New("refusing libsql base_url scheme downgrade from https to http")
	}
	origHost := strings.ToLower(strings.TrimSuffix(orig.Hostname(), "."))
	candHost := strings.ToLower(strings.TrimSuffix(cand.Hostname(), "."))
	if candHost != origHost && !strings.HasSuffix(candHost, "."+origHost) {
		return "", fmt.Errorf("refusing libsql base_url host redirect from %q to %q", origHost, candHost)
	}
	return cand.String(), nil
}
