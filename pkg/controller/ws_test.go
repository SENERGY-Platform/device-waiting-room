/*
 * Copyright (c) 2026 InfAI (CC SES)
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *    http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package controller

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/SENERGY-Platform/device-waiting-room/pkg/configuration"
	"github.com/SENERGY-Platform/device-waiting-room/pkg/model"
	"github.com/golang-jwt/jwt"
	"github.com/gorilla/websocket"
)

type syncBuffer struct {
	mux sync.Mutex
	buf bytes.Buffer
}

func (this *syncBuffer) Write(p []byte) (int, error) {
	this.mux.Lock()
	defer this.mux.Unlock()
	return this.buf.Write(p)
}

func (this *syncBuffer) String() string {
	this.mux.Lock()
	defer this.mux.Unlock()
	return this.buf.String()
}

func newWsTestController(t *testing.T, pubRsaKey string) (*Controller, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	config := configuration.Config{WsPingPeriod: "1h", JwtPubRsaKey: pubRsaKey}
	config.SetLogger(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	return New(config, nil), logs
}

// startWsServer serves a single websocket connection through ctrl.HandleWs.
// The returned channel is closed once HandleWs has returned.
func startWsServer(t *testing.T, ctrl *Controller) (url string, handlerDone <-chan struct{}) {
	t.Helper()
	done := make(chan struct{})
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			t.Error(err)
			return
		}
		ctrl.HandleWs(conn)
		close(done)
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http"), done
}

func dialWs(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func waitForHandler(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("HandleWs did not return after the connection ended")
	}
}

func logEntries(t *testing.T, logs *syncBuffer) []map[string]any {
	t.Helper()
	result := []map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		entry := map[string]any{}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err, line)
		}
		result = append(result, entry)
	}
	return result
}

func findLogEntry(t *testing.T, entries []map[string]any, msg string) map[string]any {
	t.Helper()
	for _, entry := range entries {
		if entry["msg"] == msg {
			return entry
		}
	}
	t.Fatalf("no log entry %q in %v", msg, entries)
	return nil
}

func assertNoErrorLogs(t *testing.T, entries []map[string]any) {
	t.Helper()
	for _, entry := range entries {
		if entry["level"] == slog.LevelError.String() {
			t.Errorf("unexpected ERROR log entry: %v", entry)
		}
	}
}

// dropConnection closes the TCP connection without sending a websocket close frame,
// as a crashed client or a proxy cutting the connection would.
func dropConnection(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	if err := conn.NetConn().Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHandleWsLogsConnectionDroppedByClientAtInfoWithConnectionContext(t *testing.T) {
	ctrl, logs := newWsTestController(t, "")
	url, done := startWsServer(t, ctrl)
	conn := dialWs(t, url)

	dropConnection(t, conn)
	waitForHandler(t, done)

	entries := logEntries(t, logs)
	assertNoErrorLogs(t, entries)
	entry := findLogEntry(t, entries, "unable to read ws message")
	if entry["level"] != slog.LevelInfo.String() {
		t.Errorf("level = %v, want INFO", entry["level"])
	}
	if !strings.Contains(fmt.Sprint(entry["error"]), "close 1006") {
		t.Errorf("error = %v, want close 1006", entry["error"])
	}
	if entry["remote_addr"] == nil || entry["remote_addr"] == "" {
		t.Errorf("missing remote_addr: %v", entry)
	}
	if entry["connection_duration"] == nil {
		t.Errorf("missing connection_duration: %v", entry)
	}
	if _, ok := entry["user_id"]; ok {
		t.Errorf("user_id set before authentication: %v", entry)
	}
}

// newTestToken returns a token for userId, valid for an hour, and the base64 public key that verifies it.
func newTestToken(t *testing.T, userId string) (token string, pubRsaKey string) {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubKeyBytes, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	token, err = jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"sub": userId,
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return token, base64.StdEncoding.EncodeToString(pubKeyBytes)
}

func authenticate(t *testing.T, conn *websocket.Conn, token string) {
	t.Helper()
	if err := conn.WriteJSON(model.EventMessage{Type: model.WsAuthType, Payload: "Bearer " + token}); err != nil {
		t.Fatal(err)
	}
	response := model.EventMessage{}
	if err := conn.ReadJSON(&response); err != nil {
		t.Fatal(err)
	}
	if response.Type != model.WsAuthOkType {
		t.Fatalf("auth response = %v, want %s", response, model.WsAuthOkType)
	}
}

// readMessages reads count messages from conn, failing the test if the connection ends or stalls first.
func readMessages(t *testing.T, conn *websocket.Conn, count int) []model.EventMessage {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	result := []model.EventMessage{}
	for len(result) < count {
		msg := model.EventMessage{}
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("read message %d of %d: %v", len(result)+1, count, err)
		}
		result = append(result, msg)
	}
	return result
}

func TestHandleWsLogsUserIdButNotTokenAfterAuthentication(t *testing.T) {
	token, pubRsaKey := newTestToken(t, "test-user-id")
	ctrl, logs := newWsTestController(t, pubRsaKey)
	url, done := startWsServer(t, ctrl)
	conn := dialWs(t, url)

	authenticate(t, conn, token)

	dropConnection(t, conn)
	waitForHandler(t, done)

	entries := logEntries(t, logs)
	assertNoErrorLogs(t, entries)
	entry := findLogEntry(t, entries, "unable to read ws message")
	if entry["user_id"] != "test-user-id" {
		t.Errorf("user_id = %v, want test-user-id", entry["user_id"])
	}
	signature := token[strings.LastIndex(token, ".")+1:]
	if strings.Contains(logs.String(), signature) {
		t.Error("log output contains the auth token")
	}
}

// Run with -race: before every write went through one goroutine, concurrent events raced on the
// connection and could panic with "concurrent write to websocket connection".
func TestHandleWsDeliversEventsTriggeredConcurrently(t *testing.T) {
	const senders, eventsPerSender = 20, 25
	token, pubRsaKey := newTestToken(t, "test-user-id")
	ctrl, logs := newWsTestController(t, pubRsaKey)
	url, _ := startWsServer(t, ctrl)
	conn := dialWs(t, url)
	authenticate(t, conn, token)

	wg := sync.WaitGroup{}
	for range senders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range eventsPerSender {
				ctrl.Trigger("test-user-id", model.EventUpdateUseType, strconv.Itoa(i))
			}
		}()
	}
	messages := readMessages(t, conn, senders*eventsPerSender)
	wg.Wait()

	for _, msg := range messages {
		if msg.Type != model.WsUpdateUseType {
			t.Fatalf("unexpected message %v", msg)
		}
	}
	assertNoErrorLogs(t, logEntries(t, logs))
}

func TestHandleWsDeliversEventsInTheOrderTheyWereTriggered(t *testing.T) {
	const count = 200
	token, pubRsaKey := newTestToken(t, "test-user-id")
	ctrl, _ := newWsTestController(t, pubRsaKey)
	url, _ := startWsServer(t, ctrl)
	conn := dialWs(t, url)
	authenticate(t, conn, token)

	for i := range count {
		ctrl.Trigger("test-user-id", model.EventUpdateUseType, strconv.Itoa(i))
	}
	for i, msg := range readMessages(t, conn, count) {
		if msg.Payload != strconv.Itoa(i) {
			t.Fatalf("message %d has payload %v, want %d", i, msg.Payload, i)
		}
	}
}

func TestHandleWsLogsMalformedClientMessageAtError(t *testing.T) {
	ctrl, logs := newWsTestController(t, "")
	url, done := startWsServer(t, ctrl)
	conn := dialWs(t, url)

	if err := conn.WriteMessage(websocket.TextMessage, []byte("{")); err != nil {
		t.Fatal(err)
	}
	waitForHandler(t, done)

	entry := findLogEntry(t, logEntries(t, logs), "unable to read ws message")
	if entry["level"] != slog.LevelError.String() {
		t.Errorf("level = %v, want ERROR", entry["level"])
	}
	if entry["remote_addr"] == nil || entry["remote_addr"] == "" {
		t.Errorf("missing remote_addr: %v", entry)
	}
}

func TestIsConnectionGone(t *testing.T) {
	syscallErr := func(errno syscall.Errno) error {
		return &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", errno)}
	}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"close 1006 without close frame", &websocket.CloseError{Code: websocket.CloseAbnormalClosure, Text: io.ErrUnexpectedEOF.Error()}, true},
		{"connection reset by peer", syscallErr(syscall.ECONNRESET), true},
		{"broken pipe on write", syscallErr(syscall.EPIPE), true},
		{"use of closed network connection", &net.OpError{Op: "write", Net: "tcp", Err: net.ErrClosed}, true},
		{"close frame with policy violation", &websocket.CloseError{Code: websocket.ClosePolicyViolation}, false},
		{"truncated json message", io.ErrUnexpectedEOF, false},
		{"other error", errors.New("something else"), false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isConnectionGone(test.err); got != test.want {
				t.Errorf("isConnectionGone(%v) = %v, want %v", test.err, got, test.want)
			}
		})
	}
}

// newQueueOnlySession returns a session without a writer, whose queue holds a single message.
func newQueueOnlySession(t *testing.T) *wsSession {
	t.Helper()
	ctrl, _ := newWsTestController(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &wsSession{
		ctrl:   ctrl,
		info:   &wsConnInfo{remoteAddr: "198.51.100.1:1234", start: time.Now()},
		ctx:    ctx,
		cancel: cancel,
		out:    make(chan model.EventMessage, 1),
	}
}

func TestSendWaitsForRoomInsteadOfDroppingTheMessage(t *testing.T) {
	session := newQueueOnlySession(t)
	session.send(model.EventMessage{Type: model.WsUpdateUseType, Payload: "1"})
	sent := make(chan struct{})
	go func() {
		session.send(model.EventMessage{Type: model.WsUpdateUseType, Payload: "2"})
		close(sent)
	}()

	for _, want := range []string{"1", "2"} {
		select {
		case msg := <-session.out:
			if msg.Payload != want {
				t.Fatalf("payload = %v, want %v", msg.Payload, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("message %v never reached the queue", want)
		}
	}
	<-sent
	if session.ctx.Err() != nil {
		t.Error("a full queue ended the session")
	}
}

func TestSendReturnsWhenTheSessionEndsWhileWaitingForRoom(t *testing.T) {
	session := newQueueOnlySession(t)
	session.send(model.EventMessage{Type: model.WsUpdateUseType})
	sent := make(chan struct{})
	go func() {
		session.send(model.EventMessage{Type: model.WsUpdateUseType})
		close(sent)
	}()

	session.cancel()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("send still blocked after the session ended")
	}
}

func TestLogWsErrorLogsWriteTimeoutAtWarn(t *testing.T) {
	ctrl, logs := newWsTestController(t, "")
	info := &wsConnInfo{remoteAddr: "198.51.100.1:1234", start: time.Now()}

	ctrl.logWsError(info, "unable to send ws message", &net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded})

	entry := findLogEntry(t, logEntries(t, logs), "unable to send ws message")
	if entry["level"] != slog.LevelWarn.String() {
		t.Errorf("level = %v, want WARN", entry["level"])
	}
}
