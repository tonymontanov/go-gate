/*
FILE: internal/ws/conn_lifetime_test.go

DESCRIPTION:
Unit tests of the connection lifetime rules without a server: a handler tied
to a ctx leaves both registries when that ctx is cancelled while the other
handlers of its key and channel stay, and Start after Close does not install
a supervisor. The end-to-end regression (first caller's ctx cancelled → other
and later subscriptions keep receiving) lives in futures/stream_lifetime_test.go.
*/

package ws

import (
	"context"
	"testing"
	"time"
)

// detachWait — how long to wait for an AfterFunc callback to run.
const detachWait time.Duration = time.Second

func newOfflineConn() *Conn {
	return NewConn(Config{URL: "ws://127.0.0.1:1", ReconnectInitialBackoff: 5 * time.Millisecond,
		ReconnectMaxBackoff: 50 * time.Millisecond}, nil, nil)
}

func (c *Conn) handlerCounts(key, channel string) (int, int) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.subsByKey[key]), len(c.byChannel[channel])
}

func TestConn_SubscribeContext_DetachesOnlyItsHandler(t *testing.T) {
	var c *Conn = newOfflineConn()
	defer c.Close()

	var noop = func(string, []byte) {}
	var a *Subscription = &Subscription{Channel: "futures.tickers", Payload: []string{"BTC_USDT"}, Handler: noop}
	var b *Subscription = &Subscription{Channel: "futures.tickers", Payload: []string{"BTC_USDT"}, Handler: noop}
	var other *Subscription = &Subscription{Channel: "futures.tickers", Payload: []string{"ETH_USDT"}, Handler: noop}
	var ctxA, cancelA = context.WithCancel(context.Background())
	defer cancelA()
	var ctxB, cancelB = context.WithCancel(context.Background())
	defer cancelB()

	if err := c.SubscribeContext(ctxA, a); err != nil {
		t.Fatalf("SubscribeContext a: %v", err)
	}
	if err := c.SubscribeContext(ctxB, b); err != nil {
		t.Fatalf("SubscribeContext b: %v", err)
	}
	if err := c.SubscribeContext(context.Background(), other); err != nil {
		t.Fatalf("SubscribeContext other: %v", err)
	}

	cancelA()
	var deadline time.Time = time.Now().Add(detachWait)
	var byKey, byChannel int
	for time.Now().Before(deadline) {
		byKey, byChannel = c.handlerCounts(a.key(), a.Channel)
		if byKey == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if byKey != 1 || byChannel != 2 {
		t.Fatalf("after cancelling a: key handlers=%d (want 1), channel handlers=%d (want 2)", byKey, byChannel)
	}

	cancelB()
	deadline = time.Now().Add(detachWait)
	for time.Now().Before(deadline) {
		byKey, byChannel = c.handlerCounts(a.key(), a.Channel)
		if byKey == 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if byKey != 0 || byChannel != 1 {
		t.Fatalf("after cancelling b: key handlers=%d (want 0), channel handlers=%d (want 1: ETH_USDT)", byKey, byChannel)
	}
}

func TestConn_StartAfterClose_IsNoop(t *testing.T) {
	var c *Conn = newOfflineConn()
	_ = c.Close()
	c.Start(context.Background())
	c.mu.RLock()
	var cancel context.CancelFunc = c.cancel
	c.mu.RUnlock()
	if cancel != nil {
		t.Fatal("Start after Close must not install a supervisor")
	}
	var err error = c.Subscribe(&Subscription{Channel: "futures.tickers", Payload: []string{"BTC_USDT"},
		Handler: func(string, []byte) {}})
	if err != ErrConnClosed {
		t.Fatalf("Subscribe after Close: got %v, want ErrConnClosed", err)
	}
}
