// Проверка остановки между завершением dial и публикацией нового сокета.
package ws

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/tonymontanov/go-gate/v2/internal/gatelog"
)

type closeOnDialLogger struct {
	gatelog.Logger
	conn *Conn
}

func (l *closeOnDialLogger) Info(message string, fields ...gatelog.Field) {
	if message == "ws: connected" {
		_ = l.conn.Close()
	}
}

func TestCloseDuringDialRejectsLateSocket(t *testing.T) {
	var upgrader websocket.Upgrader
	var server *httptest.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		socket, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			_ = socket.Close()
		}
	}))
	defer server.Close()
	var conn *Conn = newOfflineConn()
	conn.cfg.URL = "ws" + strings.TrimPrefix(server.URL, "http")
	conn.logger = &closeOnDialLogger{Logger: gatelog.Noop(), conn: conn}
	if err := conn.connectAndRun(context.Background()); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("после Close получили %v", err)
	}
}
