/*
FILE: futures/stream_lifetime_test.go

DESCRIPTION:
Regression tests for the lifetime of the shared section WS connection. Up to
v2.9.0 the ws.Conn supervisor ran on the ctx of the FIRST Watch* call: when
that ctx was cancelled (a consumer cancels the ctx of one stream on a symbol hot-swap,
or cancels a WatchPositions attempt to resubscribe), the socket closed for good and every other and every
later subscription of the section silently received nothing.

The fake server behaves like the venue for this purpose: it acks subscribe /
unsubscribe, keeps the set of subscribed channel|payload keys of the
connection and pushes one frame per key every lifetimePushPeriod.
*/

package futures

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/tonymontanov/go-gate/v2/futures/types"
)

// lifetimePushPeriod — how often the fake pushes a frame per subscribed key.
const lifetimePushPeriod time.Duration = 10 * time.Millisecond

// lifetimeWait — upper bound for any awaited event in these tests.
const lifetimeWait time.Duration = 3 * time.Second

// lifetimeServer — fake Gate futures WS endpoint with a per-connection key set.
type lifetimeServer struct {
	srv *httptest.Server

	mu           sync.Mutex
	conns        int
	unsubscribed []string // "channel|payload" keys, in arrival order
	unsubAuth    []bool   // whether each unsubscribe carried an auth block
}

// lifetimeRequest — the client command as the fake reads it.
type lifetimeRequest struct {
	Channel string          `json:"channel"`
	Event   string          `json:"event"`
	Payload []string        `json:"payload"`
	Auth    json.RawMessage `json:"auth"`
}

func newLifetimeServer(t *testing.T) *lifetimeServer {
	t.Helper()
	var s *lifetimeServer = &lifetimeServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *lifetimeServer) connCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns
}

// unsubscribeOf returns whether key was unsubscribed and whether that command
// carried auth.
func (s *lifetimeServer) unsubscribeOf(key string) (bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var i int
	for i = 0; i < len(s.unsubscribed); i++ {
		if s.unsubscribed[i] == key {
			return true, s.unsubAuth[i]
		}
	}
	return false, false
}

func (s *lifetimeServer) unsubscribeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.unsubscribed)
}

// lifetimeResult builds the push result of a subscribed key.
func lifetimeResult(channel string, payload []string) any {
	var contract string = payload[len(payload)-1]
	switch channel {
	case chanTickers:
		return []map[string]any{{"contract": contract, "last": "1", "mark_price": "1"}}
	case chanTrades:
		return []map[string]any{{"id": 1, "contract": contract, "size": 1, "price": "1", "create_time": 1}}
	case chanPositions:
		return []map[string]any{{"contract": contract, "size": 1, "entry_price": "1"}}
	case chanUserTrades:
		return []map[string]any{{"id": "1", "contract": contract, "order_id": "1", "size": 1, "price": "1", "role": "maker"}}
	case chanOrders:
		return []map[string]any{{"id": 1, "contract": contract, "size": 1, "left": 1, "price": "1", "status": "open"}}
	default:
		return []any{}
	}
}

func (s *lifetimeServer) serve(w http.ResponseWriter, r *http.Request) {
	var c *websocket.Conn
	var err error
	c, err = testUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.Close() }()
	s.mu.Lock()
	s.conns++
	s.mu.Unlock()

	var writeMu sync.Mutex
	var write = func(v any) {
		var raw []byte
		raw, _ = json.Marshal(v)
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = c.WriteMessage(websocket.TextMessage, raw)
	}

	var keysMu sync.Mutex
	var keys map[string]lifetimeRequest = make(map[string]lifetimeRequest)
	var done chan struct{} = make(chan struct{})
	defer close(done)

	go func() {
		var ticker *time.Ticker = time.NewTicker(lifetimePushPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}
			keysMu.Lock()
			var list []lifetimeRequest = make([]lifetimeRequest, 0, len(keys))
			var req lifetimeRequest
			for _, req = range keys {
				list = append(list, req)
			}
			keysMu.Unlock()
			var i int
			for i = 0; i < len(list); i++ {
				write(map[string]any{
					"time": time.Now().Unix(), "channel": list[i].Channel, "event": "update",
					"result": lifetimeResult(list[i].Channel, list[i].Payload),
				})
			}
		}
	}()

	for {
		var raw []byte
		_, raw, err = c.ReadMessage()
		if err != nil {
			return
		}
		var req lifetimeRequest
		if json.Unmarshal(raw, &req) != nil || len(req.Payload) == 0 {
			continue // pings carry no payload
		}
		var key string = req.Channel + "|" + strings.Join(req.Payload, ",")
		switch req.Event {
		case "subscribe":
			keysMu.Lock()
			keys[key] = req
			keysMu.Unlock()
			write(map[string]any{"time": time.Now().Unix(), "channel": req.Channel, "event": "subscribe",
				"result": map[string]any{"status": "success"}})
		case "unsubscribe":
			keysMu.Lock()
			delete(keys, key)
			keysMu.Unlock()
			s.mu.Lock()
			s.unsubscribed = append(s.unsubscribed, key)
			s.unsubAuth = append(s.unsubAuth, len(req.Auth) > 0 && string(req.Auth) != "null")
			s.mu.Unlock()
			write(map[string]any{"time": time.Now().Unix(), "channel": req.Channel, "event": "unsubscribe",
				"result": map[string]any{"status": "success"}})
		}
	}
}

// waitAbove waits until counter exceeds above.
func waitAbove(counter *atomic.Int64, above int64) bool {
	var deadline time.Time = time.Now().Add(lifetimeWait)
	for time.Now().Before(deadline) {
		if counter.Load() > above {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// waitCond waits until cond holds.
func waitCond(cond func() bool) bool {
	var deadline time.Time = time.Now().Add(lifetimeWait)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// The first Watch* opened the section connection; cancelling its ctx must end
// only its own handler: the other subscription keeps receiving, a new
// subscription after the cancel receives too, and the socket is not redialled.
func TestStream_FirstCallerCtxCancel_KeepsConnection(t *testing.T) {
	var srv *lifetimeServer = newLifetimeServer(t)
	var fut *Client = newStreamTestClient(t, wsURL(srv.srv.URL))
	defer func() { _ = fut.Stream().Close() }()

	var tickers, trades, tickersAgain atomic.Int64
	var ctx1, cancel1 = context.WithCancel(context.Background())
	defer cancel1()
	var ctx2, cancel2 = context.WithCancel(context.Background())
	defer cancel2()
	var ctx3, cancel3 = context.WithCancel(context.Background())
	defer cancel3()

	if err := fut.Stream().WatchTickers(ctx1, "BTC_USDT", func(types.Ticker) { tickers.Add(1) }, nil); err != nil {
		t.Fatalf("WatchTickers: %v", err)
	}
	if !waitAbove(&tickers, 0) {
		t.Fatal("tickers got no push")
	}
	if err := fut.Stream().WatchTrades(ctx2, "BTC_USDT", func(types.PublicTrade) { trades.Add(1) }, nil); err != nil {
		t.Fatalf("WatchTrades: %v", err)
	}
	if !waitAbove(&trades, 0) {
		t.Fatal("trades got no push")
	}

	// The caller that opened the connection goes away.
	cancel1()
	time.Sleep(5 * lifetimePushPeriod)
	var afterCancel int64 = trades.Load()
	if !waitAbove(&trades, afterCancel+2) {
		t.Fatal("trades stopped after the first caller's ctx was cancelled")
	}
	if !waitCond(func() bool { var ok, _ = srv.unsubscribeOf(chanTickers + "|BTC_USDT"); return ok }) {
		t.Fatal("cancelled subscription was not unsubscribed on the wire")
	}
	var frozen int64 = tickers.Load()
	time.Sleep(5 * lifetimePushPeriod)
	if tickers.Load() != frozen {
		t.Fatalf("cancelled handler still receives: %d → %d", frozen, tickers.Load())
	}

	if err := fut.Stream().WatchTickers(ctx3, "BTC_USDT", func(types.Ticker) { tickersAgain.Add(1) }, nil); err != nil {
		t.Fatalf("WatchTickers again: %v", err)
	}
	if !waitAbove(&tickersAgain, 0) {
		t.Fatal("subscription made after the cancel got no push")
	}
	if srv.connCount() != 1 {
		t.Fatalf("connection was redialled: %d connections, want 1", srv.connCount())
	}
}

// Two handlers on one channel|payload key (WatchMarkPrice rides the tickers
// subscription of WatchTickers): cancelling one must keep the server
// subscription and the other handler.
func TestStream_SharedKey_CancelOneHandlerKeepsServerSubscription(t *testing.T) {
	var srv *lifetimeServer = newLifetimeServer(t)
	var fut *Client = newStreamTestClient(t, wsURL(srv.srv.URL))
	defer func() { _ = fut.Stream().Close() }()

	var mark, last atomic.Int64
	var ctxMark, cancelMark = context.WithCancel(context.Background())
	defer cancelMark()
	var ctxLast, cancelLast = context.WithCancel(context.Background())
	defer cancelLast()

	if err := fut.Stream().WatchMarkPrice(ctxMark, "BTC_USDT", func(types.Ticker) { mark.Add(1) }, nil); err != nil {
		t.Fatalf("WatchMarkPrice: %v", err)
	}
	if err := fut.Stream().WatchTickers(ctxLast, "BTC_USDT", func(types.Ticker) { last.Add(1) }, nil); err != nil {
		t.Fatalf("WatchTickers: %v", err)
	}
	if !waitAbove(&mark, 0) || !waitAbove(&last, 0) {
		t.Fatal("handlers got no push")
	}

	cancelMark()
	time.Sleep(5 * lifetimePushPeriod)
	var afterCancel int64 = last.Load()
	if !waitAbove(&last, afterCancel+2) {
		t.Fatal("remaining handler of the shared key stopped receiving")
	}
	if srv.unsubscribeCount() != 0 {
		t.Fatalf("server subscription was cancelled while another handler still uses it (%d unsubscribes)", srv.unsubscribeCount())
	}

	cancelLast()
	if !waitCond(func() bool { var ok, _ = srv.unsubscribeOf(chanTickers + "|BTC_USDT"); return ok }) {
		t.Fatal("last handler gone, but the key was not unsubscribed")
	}
}

// The resubscribe path on the private channels of the same socket:
// WatchPositions opened the connection and its ctx is cancelled to resubscribe.
// The fill stream must survive; the private unsubscribe must carry auth; a
// fresh WatchPositions must receive again.
func TestStream_PrivateFirstCallerCtxCancel_KeepsFills(t *testing.T) {
	var restSrv *httptest.Server = accountsRESTServer(t, 12345)
	defer restSrv.Close()
	var srv *lifetimeServer = newLifetimeServer(t)
	var fut *Client = newPrivateStreamTestClient(t, wsURL(srv.srv.URL), restSrv.URL)
	defer func() { _ = fut.Stream().Close() }()

	var positions, fills, positionsAgain atomic.Int64
	var ctxPos, cancelPos = context.WithCancel(context.Background())
	defer cancelPos()
	var ctxFills, cancelFills = context.WithCancel(context.Background())
	defer cancelFills()
	var ctxPos2, cancelPos2 = context.WithCancel(context.Background())
	defer cancelPos2()

	if err := fut.Stream().WatchPositions(ctxPos, "BTC_USDT",
		func([]types.PositionInfo) { positions.Add(1) }, nil); err != nil {
		t.Fatalf("WatchPositions: %v", err)
	}
	if !waitAbove(&positions, 0) {
		t.Fatal("positions got no push")
	}
	if err := fut.Stream().WatchUserTrades(ctxFills, "BTC_USDT",
		func([]types.UserTrade) { fills.Add(1) }, nil); err != nil {
		t.Fatalf("WatchUserTrades: %v", err)
	}
	if !waitAbove(&fills, 0) {
		t.Fatal("user trades got no push")
	}

	cancelPos()
	time.Sleep(5 * lifetimePushPeriod)
	var afterCancel int64 = fills.Load()
	if !waitAbove(&fills, afterCancel+2) {
		t.Fatal("fill stream stopped after the WatchPositions ctx was cancelled")
	}
	var unsubscribed, withAuth bool
	if !waitCond(func() bool {
		unsubscribed, withAuth = srv.unsubscribeOf(chanPositions + "|12345,BTC_USDT")
		return unsubscribed
	}) {
		t.Fatal("cancelled position subscription was not unsubscribed on the wire")
	}
	if !withAuth {
		t.Fatal("private unsubscribe was sent without auth")
	}

	if err := fut.Stream().WatchPositions(ctxPos2, "BTC_USDT",
		func([]types.PositionInfo) { positionsAgain.Add(1) }, nil); err != nil {
		t.Fatalf("WatchPositions again: %v", err)
	}
	if !waitAbove(&positionsAgain, 0) {
		t.Fatal("re-subscribed positions got no push")
	}
	if srv.connCount() != 1 {
		t.Fatalf("connection was redialled: %d connections, want 1", srv.connCount())
	}
}
