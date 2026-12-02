package controller

import (
	"context"
	"errors"
	"net"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/SENERGY-Platform/device-waiting-room/pkg/auth"
	"github.com/SENERGY-Platform/device-waiting-room/pkg/model"
	"github.com/gorilla/websocket"
)

const (
	// wsSendBufferSize is how many messages may wait for a connection's writer before send blocks.
	wsSendBufferSize = 256
	// wsWriteTimeout bounds a single write, so a client that stopped reading cannot hold the writer,
	// and with it every send waiting for room in the queue.
	wsWriteTimeout = 10 * time.Second
)

// wsConnInfo identifies a websocket connection in log entries.
// It holds the user id once the client has authenticated, never the token.
type wsConnInfo struct {
	remoteAddr string
	start      time.Time
	mux        sync.Mutex
	userId     string
}

func (this *wsConnInfo) setUserId(userId string) {
	this.mux.Lock()
	defer this.mux.Unlock()
	this.userId = userId
}

func (this *wsConnInfo) logAttrs() []any {
	this.mux.Lock()
	defer this.mux.Unlock()
	attrs := []any{
		"remote_addr", this.remoteAddr,
		"connection_duration", time.Since(this.start).Round(time.Millisecond).String(),
	}
	if this.userId != "" {
		attrs = append(attrs, "user_id", this.userId)
	}
	return attrs
}

// isConnectionGone reports whether err only says that the connection no longer exists:
// the peer dropped it without a close frame (close 1006), reset it, or it was already closed locally.
// Clients on unstable networks, crashed clients and proxies cutting connections end up here;
// none of it needs someone to act.
func isConnectionGone(err error) bool {
	return websocket.IsCloseError(err, websocket.CloseAbnormalClosure) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE)
}

// isTimeout reports whether err is a deadline that ran out, e.g. a write to a client that stopped reading.
func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// logWsError logs err with the connection context: at INFO if the connection is just gone,
// at WARN if the client stopped keeping up, otherwise at ERROR.
func (this *Controller) logWsError(info *wsConnInfo, msg string, err error, attrs ...any) {
	attrs = append(append([]any{"error", err}, attrs...), info.logAttrs()...)
	switch {
	case isConnectionGone(err):
		this.config.GetLogger().Info(msg, attrs...)
	case isTimeout(err):
		this.config.GetLogger().Warn(msg, attrs...)
	default:
		this.config.GetLogger().Error(msg, attrs...)
	}
}

// wsSession is one websocket connection. gorilla/websocket allows a single writer per connection,
// so every message goes through out, and only the goroutine running write touches the connection
// for writing. The channel is never closed, because any goroutine may still send; the session ends
// with ctx instead.
type wsSession struct {
	ctrl   *Controller
	conn   *websocket.Conn
	connId string
	info   *wsConnInfo
	ctx    context.Context
	cancel context.CancelFunc
	out    chan model.EventMessage
}

// send queues msg for the writer. With a full queue it waits for room or for the session to end;
// it cannot wait forever, because every write of the writer either finishes within wsWriteTimeout
// or ends the session. A burst of events thus slows the request that causes it, instead of
// disconnecting a client that is merely behind.
func (this *wsSession) send(msg model.EventMessage) {
	if this.ctx.Err() != nil {
		return
	}
	select {
	case this.out <- msg:
	case <-this.ctx.Done():
	}
}

func (this *wsSession) sendError(err string) {
	this.send(model.EventMessage{Type: model.WsErrorType, Payload: err})
}

// write sends queued messages and pings until the session ends. It is the only writer of the connection.
func (this *wsSession) write(pingPeriod time.Duration) {
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-this.ctx.Done():
			return
		case msg := <-this.out:
			err := this.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
			if err == nil {
				err = this.conn.WriteJSON(msg)
			}
			if err != nil {
				this.ctrl.logWsError(this.info, "unable to send ws message", err, "type", msg.Type)
				this.cancel()
				return
			}
		case <-ticker.C:
			err := this.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(wsWriteTimeout))
			if err != nil {
				this.ctrl.logWsError(this.info, "error while sending ws ping", err)
				this.cancel()
				return
			}
		}
	}
}

// read handles client messages until the connection ends.
func (this *wsSession) read() {
	defer this.cancel()
	for {
		msg := model.EventMessage{}
		err := this.conn.ReadJSON(&msg)
		if err != nil {
			// once the session has ended, the read fails because the connection was closed locally
			if this.ctx.Err() == nil && !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseNoStatusReceived, websocket.CloseGoingAway) {
				this.ctrl.logWsError(this.info, "unable to read ws message", err)
			}
			return
		}
		switch msg.Type {
		case model.WsAuthType:
			this.ctrl.handleWsAuth(this, msg)
		default:
			this.ctrl.config.GetLogger().Debug("unknown ws message --> ignore client ws message", "message", msg)
		}
	}
}

func (this *Controller) HandleWs(conn *websocket.Conn) {
	defer conn.Close()
	connId := conn.RemoteAddr().String()
	info := &wsConnInfo{remoteAddr: connId, start: time.Now()}
	defer this.Unsubscribe(connId)
	pingPeriod, err := time.ParseDuration(this.config.WsPingPeriod)
	if err != nil {
		this.config.GetLogger().Error("unable to start websocket ping", append([]any{"error", err}, info.logAttrs()...)...)
		debug.PrintStack()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &wsSession{
		ctrl:   this,
		conn:   conn,
		connId: connId,
		info:   info,
		ctx:    ctx,
		cancel: cancel,
		out:    make(chan model.EventMessage, wsSendBufferSize),
	}
	go session.read()
	session.write(pingPeriod)
}

func (this *Controller) handleWsAuth(session *wsSession, msg model.EventMessage) {
	this.Unsubscribe(session.connId)
	payloadStr, ok := msg.Payload.(string)
	if !ok {
		session.sendError("payload must be string")
		return
	}
	token, err := auth.ParseAndValidateToken(payloadStr, this.config.JwtPubRsaKey)
	if err != nil {
		session.sendError(err.Error())
		return
	}
	if token.IsExpired() {
		session.sendError("expired auth token")
		return
	}
	session.info.setUserId(token.GetUserId())
	// queued before the subscription exists, so no event can overtake it
	session.send(model.EventMessage{Type: model.WsAuthOkType})
	this.Subscribe(session.connId, token.GetUserId(), func(eventType string, payload any) {
		if token.IsExpired() {
			this.Unsubscribe(session.connId)
			session.send(model.EventMessage{Type: model.WsAuthRequestType})
			return
		}
		session.send(model.EventMessage{Type: eventType, Payload: payload})
	})
}
