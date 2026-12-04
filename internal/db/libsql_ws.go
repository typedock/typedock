package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"golang.org/x/net/websocket"
)

const (
	hranaWSStreamID        = 1
	hranaWSMaxPayloadBytes = 16 << 20
	hranaWSDefaultTimeout  = 15 * time.Second
	hranaWSDialTimeout     = 5 * time.Second
)

// hranaAuthError indicates the server accepted the WebSocket upgrade and
// explicitly rejected authentication in Hrana's hello handshake.
type hranaAuthError struct {
	code    string
	message string
}

func (e *hranaAuthError) Error() string {
	if e.code != "" {
		return fmt.Sprintf("libsql auth error (%s): %s", e.code, e.message)
	}
	return fmt.Sprintf("libsql auth error: %s", e.message)
}

// hranaWSUpgradeError indicates the server rejected the WebSocket handshake
// (e.g. an HTTP-only endpoint such as Bunny Database).
type hranaWSUpgradeError struct {
	err error
}

func (e *hranaWSUpgradeError) Error() string {
	return fmt.Sprintf("libsql websocket handshake failed: %v", e.err)
}

func (e *hranaWSUpgradeError) Unwrap() error {
	return e.err
}

// hranaWSSendError indicates the WebSocket connection failed before the request
// could be transmitted (safe for database/sql to retry via driver.ErrBadConn).
type hranaWSSendError struct {
	err error
}

func (e *hranaWSSendError) Error() string { return e.err.Error() }
func (e *hranaWSSendError) Unwrap() error { return e.err }

type hranaWSHelloMsg struct {
	Type string  `json:"type"`
	JWT  *string `json:"jwt"`
}

type hranaWSRequestMsg struct {
	Type      string         `json:"type"`
	RequestID int32          `json:"request_id"`
	Request   hranaWSReqBody `json:"request"`
}

type hranaWSReqBody struct {
	Type     string     `json:"type"`
	StreamID int32      `json:"stream_id"`
	Stmt     *hranaStmt `json:"stmt,omitempty"`
}

type hranaWSServerMsg struct {
	Type      string `json:"type"`
	RequestID int32  `json:"request_id"`
	Response  *struct {
		Type   string           `json:"type"`
		Result *hranaExecResult `json:"result"`
	} `json:"response"`
	Error *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
}

type hranaWSClient struct {
	ws      *websocket.Conn
	replIdx *atomic.Uint64
	reqID   int32
	broken  bool
}

func dialHranaWS(ctx context.Context, target libsqlTarget, replIdx *atomic.Uint64) (*hranaWSClient, error) {
	cfg, err := websocket.NewConfig(target.wsEndpoint, target.origin)
	if err != nil {
		return nil, fmt.Errorf("build libsql websocket config: %w", err)
	}
	cfg.Protocol = []string{"hrana3", "hrana2"}
	cfg.Header = make(http.Header)
	if target.token != "" {
		cfg.Header.Set("Authorization", "Bearer "+target.token)
	}
	cfg.Dialer = &net.Dialer{
		Timeout:   hranaWSDialTimeout,
		KeepAlive: 30 * time.Second,
	}

	dialCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, hranaWSDialTimeout)
		defer cancel()
	}

	ws, err := cfg.DialContext(dialCtx)
	if err != nil {
		var dialErr *websocket.DialError
		if errors.As(err, &dialErr) {
			if isWSProtocolRejection(dialErr.Err) {
				return nil, &hranaWSUpgradeError{err: err}
			}
		}
		return nil, err
	}
	ws.MaxPayloadBytes = hranaWSMaxPayloadBytes

	client := &hranaWSClient{
		ws:      ws,
		replIdx: replIdx,
	}

	var jwtPtr *string
	if target.token != "" {
		tok := target.token
		jwtPtr = &tok
	}
	helloResp, err := client.roundTrip(dialCtx, hranaWSHelloMsg{
		Type: "hello",
		JWT:  jwtPtr,
	})
	if err != nil {
		_ = ws.Close()
		return nil, &hranaWSUpgradeError{err: err}
	}
	switch helloResp.Type {
	case "hello_ok":
	case "hello_error":
		_ = ws.Close()
		code, msg := "", "authentication rejected"
		if helloResp.Error != nil {
			code = helloResp.Error.Code
			msg = helloResp.Error.Message
		}
		return nil, &hranaAuthError{code: code, message: msg}
	default:
		_ = ws.Close()
		return nil, &hranaWSUpgradeError{err: fmt.Errorf("unexpected hello response type %q", helloResp.Type)}
	}

	if _, err := client.sendRequest(dialCtx, hranaWSReqBody{
		Type:     "open_stream",
		StreamID: hranaWSStreamID,
	}); err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("open libsql websocket stream: %w", err)
	}

	return client, nil
}

func isWSProtocolRejection(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, websocket.ErrBadStatus) ||
		errors.Is(err, websocket.ErrBadUpgrade) ||
		errors.Is(err, websocket.ErrBadWebSocketOrigin) ||
		errors.Is(err, websocket.ErrBadWebSocketProtocol) ||
		errors.Is(err, websocket.ErrBadWebSocketVersion) ||
		errors.Is(err, websocket.ErrChallengeResponse)
}

func (w *hranaWSClient) exec(ctx context.Context, stmt *hranaStmt) (*hranaExecResult, error) {
	if w.broken {
		return nil, &hranaWSSendError{err: errors.New("libsql websocket connection is closed")}
	}
	resp, err := w.sendRequest(ctx, hranaWSReqBody{
		Type:     "execute",
		StreamID: hranaWSStreamID,
		Stmt:     stmt,
	})
	if err != nil {
		return nil, err
	}
	if resp.Response == nil || resp.Response.Result == nil {
		return &hranaExecResult{}, nil
	}
	updateReplicationIndex(w.replIdx, resp.Response.Result.ReplicationIndex)
	return resp.Response.Result, nil
}

func (w *hranaWSClient) close() error {
	if w.ws == nil {
		return nil
	}
	if !w.broken {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		_, _ = w.sendRequest(ctx, hranaWSReqBody{
			Type:     "close_stream",
			StreamID: hranaWSStreamID,
		})
		cancel()
	}
	w.broken = true
	err := w.ws.Close()
	w.ws = nil
	return err
}

func (w *hranaWSClient) sendRequest(ctx context.Context, req hranaWSReqBody) (*hranaWSServerMsg, error) {
	w.reqID++
	id := w.reqID
	msg, err := w.roundTrip(ctx, hranaWSRequestMsg{
		Type:      "request",
		RequestID: id,
		Request:   req,
	})
	if err != nil {
		return nil, err
	}
	if msg.RequestID != id {
		w.markBroken()
		return nil, fmt.Errorf("libsql websocket request_id mismatch: got %d, want %d", msg.RequestID, id)
	}
	switch msg.Type {
	case "response_ok":
		return msg, nil
	case "response_error":
		code, errMsg := "UNKNOWN", "unknown error"
		if msg.Error != nil {
			if msg.Error.Code != "" {
				code = msg.Error.Code
			}
			if msg.Error.Message != "" {
				errMsg = msg.Error.Message
			}
		}
		return nil, fmt.Errorf("libsql error (%s): %s", code, errMsg)
	default:
		w.markBroken()
		return nil, fmt.Errorf("unexpected libsql websocket message type %q", msg.Type)
	}
}

func (w *hranaWSClient) roundTrip(ctx context.Context, payload any) (*hranaWSServerMsg, error) {
	if w.broken || w.ws == nil {
		return nil, &hranaWSSendError{err: errors.New("libsql websocket connection is closed")}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(hranaWSDefaultTimeout)
	}
	if err := w.ws.SetDeadline(deadline); err != nil {
		w.markBroken()
		return nil, &hranaWSSendError{err: err}
	}
	var stopCancel func() bool
	if ctx.Done() != nil {
		stopCancel = context.AfterFunc(ctx, func() {
			_ = w.ws.SetDeadline(time.Now())
		})
		defer stopCancel()
	}

	if err := websocket.Message.Send(w.ws, string(raw)); err != nil {
		w.markBroken()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &hranaWSSendError{err: err}
	}

	var reply string
	if err := websocket.Message.Receive(w.ws, &reply); err != nil {
		w.markBroken()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}

	var msg hranaWSServerMsg
	if err := json.Unmarshal([]byte(reply), &msg); err != nil {
		w.markBroken()
		return nil, fmt.Errorf("decode libsql websocket response: %w", err)
	}
	return &msg, nil
}

func (w *hranaWSClient) markBroken() {
	w.broken = true
	if w.ws != nil {
		_ = w.ws.Close()
	}
}
