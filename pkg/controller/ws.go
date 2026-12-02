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

// logWsError logs err with the connection context, at INFO if the connection is just gone, otherwise at ERROR.
func (this *Controller) logWsError(info *wsConnInfo, msg string, err error) {
	attrs := append([]any{"error", err}, info.logAttrs()...)
	if isConnectionGone(err) {
		this.config.GetLogger().Info(msg, attrs...)
		return
	}
	this.config.GetLogger().Error(msg, attrs...)
}

func (this *Controller) HandleWs(conn *websocket.Conn) {
	defer conn.Close()
	connId := conn.RemoteAddr().String()
	info := &wsConnInfo{remoteAddr: connId, start: time.Now()}
	defer this.Unsubscribe(connId)
	ctx, close := context.WithCancel(context.Background())
	err := this.startPing(ctx, conn, info)
	if err != nil {
		this.config.GetLogger().Error("unable to start websocket ping", append([]any{"error", err}, info.logAttrs()...)...)
		debug.PrintStack()
		close()
		return
	}
	go func() {
		defer close()
		for {
			msg := model.EventMessage{}
			err := conn.ReadJSON(&msg)
			if err != nil && websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseNoStatusReceived, websocket.CloseGoingAway) {
				return
			}
			if err != nil {
				this.logWsError(info, "unable to read ws message", err)
				return
			}
			switch msg.Type {
			case model.WsAuthType:
				err = this.handleWsAuth(connId, info, close, conn, msg)
				if err != nil {
					this.logWsError(info, "unable to handle ws auth", err)
					return
				}
			default:
				this.config.GetLogger().Debug("unknown ws message --> ignore client ws message", "message", msg)
			}
		}
	}()
	<-ctx.Done()
}

func (this *Controller) wsSendError(conn *websocket.Conn, err string) error {
	return conn.WriteJSON(model.EventMessage{
		Type:    model.WsErrorType,
		Payload: err,
	})
}

func (this *Controller) wsSendAuthRequest(conn *websocket.Conn) error {
	return conn.WriteJSON(model.EventMessage{
		Type: model.WsAuthRequestType,
	})
}

func (this *Controller) handleWsAuth(connId string, info *wsConnInfo, close func(), conn *websocket.Conn, msg model.EventMessage) error {
	this.Unsubscribe(connId)
	payloadStr, ok := msg.Payload.(string)
	if !ok {
		return this.wsSendError(conn, "payload must be string")
	}
	token, err := auth.ParseAndValidateToken(payloadStr, this.config.JwtPubRsaKey)
	if err != nil {
		return this.wsSendError(conn, err.Error())
	}
	if token.IsExpired() {
		return this.wsSendError(conn, "expired auth token")
	}
	info.setUserId(token.GetUserId())
	this.Subscribe(connId, token.GetUserId(), func(eventType string, payload any) {
		if token.IsExpired() {
			this.Unsubscribe(connId)
			err := this.wsSendAuthRequest(conn)
			if err != nil {
				this.logWsError(info, "unable to send auth request", err)
				close()
			}
			return
		}
		err := conn.WriteJSON(model.EventMessage{
			Type:    eventType,
			Payload: payload,
		})
		if err != nil {
			this.logWsError(info, "unable to send update message", err)
			close()
		}
	})
	err = conn.WriteJSON(model.EventMessage{
		Type: model.WsAuthOkType,
	})
	return err
}
