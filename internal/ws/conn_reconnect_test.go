/*
FILE: internal/ws/conn_reconnect_test.go

DESCRIPTION:
Unit tests of Conn.Reconnect without a server: no socket → no-op (nil), a
closed Conn → ErrConnClosed. The end-to-end path (socket dropped, redial,
Reset hooks, resubscribe) lives in futures/stream_reconnect_test.go and
spot/stream_reconnect_test.go.
*/

package ws

import (
	"context"
	"errors"
	"testing"
)

func TestConn_Reconnect_NoSocketIsNoop(t *testing.T) {
	var c *Conn = newOfflineConn()
	defer c.Close()
	if err := c.Reconnect("not started"); err != nil {
		t.Fatalf("Reconnect before Start: %v, want nil", err)
	}
	// Started, but the dial target refuses: the supervisor is between attempts.
	c.Start(context.Background())
	if err := c.Reconnect("between dial attempts"); err != nil {
		t.Fatalf("Reconnect without a socket: %v, want nil", err)
	}
}

func TestConn_Reconnect_AfterCloseReportsClosed(t *testing.T) {
	var c *Conn = newOfflineConn()
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := c.Reconnect("closed"); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("Reconnect after Close: %v, want ErrConnClosed", err)
	}
}
