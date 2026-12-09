/*
FILE: futures/stream_reconnect_test.go

DESCRIPTION:
End-to-end tests of StreamClient.Reconnect and of the subscription lifetime on
a symbol swap, against the fake venue of stream_lifetime_test.go (it pushes one
frame per subscribed key of a connection, so a handler receives after a
reconnect only if its key was resubscribed on the new socket).

  - Reconnect drops the socket; the supervisor redials, the reset hook of
    WatchOrdersWithReset fires exactly once, and public and private streams
    receive again on the new socket.
  - Reconnect before any Watch* is a no-op; after Close it reports an error.
  - A consumer switching contract A → B → A (cancelling the ctx of the old
    contract's streams each time) keeps its other streams on the same socket,
    and the re-subscribed contract A receives again.
*/

package futures

import (
	"context"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tonymontanov/go-gate/v2/futures/types"
)

func TestStream_Reconnect_RedialsResubscribesAndFiresReset(t *testing.T) {
	var restSrv *httptest.Server = accountsRESTServer(t, 12345)
	defer restSrv.Close()
	var srv *lifetimeServer = newLifetimeServer(t)
	var fut *Client = newPrivateStreamTestClient(t, wsURL(srv.srv.URL), restSrv.URL)
	defer func() { _ = fut.Stream().Close() }()

	var ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	var tickers, fills, orders, resets atomic.Int64

	if err := fut.Stream().WatchTickers(ctx, "BTC_USDT", func(types.Ticker) { tickers.Add(1) }, nil); err != nil {
		t.Fatalf("WatchTickers: %v", err)
	}
	// The socket is up before the order subscription is registered: the hook
	// must not fire for the initial subscribe.
	if !waitAbove(&tickers, 0) {
		t.Fatal("tickers got no push")
	}
	if err := fut.Stream().WatchUserTrades(ctx, "BTC_USDT", func([]types.UserTrade) { fills.Add(1) }, nil); err != nil {
		t.Fatalf("WatchUserTrades: %v", err)
	}
	if err := fut.Stream().WatchOrdersWithReset(ctx, "BTC_USDT",
		func([]types.OrderInfo) { orders.Add(1) }, nil, func() { resets.Add(1) }); err != nil {
		t.Fatalf("WatchOrdersWithReset: %v", err)
	}
	if !waitAbove(&fills, 0) || !waitAbove(&orders, 0) {
		t.Fatal("private streams got no push")
	}
	if resets.Load() != 0 {
		t.Fatalf("reset hook fired %d times on an already open socket, want 0", resets.Load())
	}

	if err := fut.Stream().Reconnect("test: silent private stream"); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	if !waitCond(func() bool { return srv.connCount() == 2 }) {
		t.Fatalf("socket was not redialled: %d connections, want 2", srv.connCount())
	}
	if !waitCond(func() bool { return resets.Load() == 1 }) {
		t.Fatalf("reset hook fired %d times after the reconnect, want 1", resets.Load())
	}
	// Every key was resubscribed on the new socket: each stream receives again.
	var tickersAfter, fillsAfter, ordersAfter int64 = tickers.Load(), fills.Load(), orders.Load()
	if !waitAbove(&tickers, tickersAfter+2) || !waitAbove(&fills, fillsAfter+2) || !waitAbove(&orders, ordersAfter+2) {
		t.Fatalf("streams did not resume after the reconnect: tickers %d→%d fills %d→%d orders %d→%d",
			tickersAfter, tickers.Load(), fillsAfter, fills.Load(), ordersAfter, orders.Load())
	}
	time.Sleep(5 * lifetimePushPeriod)
	if srv.connCount() != 2 || resets.Load() != 1 {
		t.Fatalf("after settling: %d connections (want 2), %d resets (want 1)", srv.connCount(), resets.Load())
	}
}

func TestStream_Reconnect_BeforeAnyWatchAndAfterClose(t *testing.T) {
	var fut *Client = newStreamTestClient(t, "ws://127.0.0.1:1")
	if err := fut.Stream().Reconnect("nothing to drop"); err != nil {
		t.Fatalf("Reconnect before any Watch*: %v, want nil", err)
	}
	if err := fut.Stream().Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := fut.Stream().Reconnect("closed"); err == nil {
		t.Fatal("Reconnect after Close: nil, want an error")
	}
}

// A consumer swaps its contract A → B → A: each swap cancels the ctx of the old
// contract's streams and subscribes the new one, while a private stream lives
// on its own ctx. The private stream must not stop, the socket must not be
// redialled, and contract A must receive again after the swap back.
func TestStream_SymbolSwapThereAndBack_KeepsOtherStreams(t *testing.T) {
	var restSrv *httptest.Server = accountsRESTServer(t, 12345)
	defer restSrv.Close()
	var srv *lifetimeServer = newLifetimeServer(t)
	var fut *Client = newPrivateStreamTestClient(t, wsURL(srv.srv.URL), restSrv.URL)
	defer func() { _ = fut.Stream().Close() }()

	var ctxFills, cancelFills = context.WithCancel(context.Background())
	defer cancelFills()
	var fills atomic.Int64
	if err := fut.Stream().WatchUserTrades(ctxFills, "", func([]types.UserTrade) { fills.Add(1) }, nil); err != nil {
		t.Fatalf("WatchUserTrades: %v", err)
	}
	if !waitAbove(&fills, 0) {
		t.Fatal("fills got no push")
	}

	var contracts []string = []string{"BTC_USDT", "ETH_USDT", "BTC_USDT"}
	var i int
	for i = 0; i < len(contracts); i++ {
		var ctxSym, cancelSym = context.WithCancel(context.Background())
		var tickers, trades atomic.Int64
		if err := fut.Stream().WatchTickers(ctxSym, contracts[i], func(types.Ticker) { tickers.Add(1) }, nil); err != nil {
			cancelSym()
			t.Fatalf("swap %d WatchTickers(%s): %v", i, contracts[i], err)
		}
		if err := fut.Stream().WatchTrades(ctxSym, contracts[i], func(types.PublicTrade) { trades.Add(1) }, nil); err != nil {
			cancelSym()
			t.Fatalf("swap %d WatchTrades(%s): %v", i, contracts[i], err)
		}
		if !waitAbove(&tickers, 0) || !waitAbove(&trades, 0) {
			cancelSym()
			t.Fatalf("swap %d: streams of %s got no push", i, contracts[i])
		}
		var fillsNow int64 = fills.Load()
		if !waitAbove(&fills, fillsNow+2) {
			cancelSym()
			t.Fatalf("swap %d: fill stream stopped", i)
		}
		cancelSym()
		var key string = chanTickers + "|" + contracts[i]
		if !waitCond(func() bool { var ok, _ = srv.unsubscribeOf(key); return ok }) {
			t.Fatalf("swap %d: %s was not unsubscribed after its ctx was cancelled", i, key)
		}
	}

	var fillsEnd int64 = fills.Load()
	if !waitAbove(&fills, fillsEnd+2) {
		t.Fatal("fill stream stopped after the swaps")
	}
	if srv.connCount() != 1 {
		t.Fatalf("connection was redialled: %d connections, want 1", srv.connCount())
	}
}
