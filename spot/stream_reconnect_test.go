/*
FILE: spot/stream_reconnect_test.go

DESCRIPTION:
End-to-end tests of the spot WatchOrdersWithReset hook and of
StreamClient.Reconnect against a fake venue that, like the real one for this
purpose, acks subscribe / unsubscribe, keeps the subscribed channel|payload keys
per connection and pushes one frame per key every spotPushPeriod. A handler
receives after a reconnect only if its key was resubscribed on the new socket.
*/

package spot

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
	gate "github.com/tonymontanov/go-gate/v2"
	"github.com/tonymontanov/go-gate/v2/spot/types"
)

// spotPushPeriod — how often the fake pushes a frame per subscribed key.
const spotPushPeriod time.Duration = 10 * time.Millisecond

// spotWait — upper bound for any awaited event in these tests.
const spotWait time.Duration = 3 * time.Second

// spotFakeVenue — fake Gate spot WS endpoint with a per-connection key set.
type spotFakeVenue struct {
	srv *httptest.Server

	mu    sync.Mutex
	conns int
}

// spotFakeRequest — the client command as the fake reads it.
type spotFakeRequest struct {
	Channel string   `json:"channel"`
	Event   string   `json:"event"`
	Payload []string `json:"payload"`
}

func newSpotFakeVenue(t *testing.T) *spotFakeVenue {
	t.Helper()
	var v *spotFakeVenue = &spotFakeVenue{}
	v.srv = httptest.NewServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.srv.Close)
	return v
}

func (v *spotFakeVenue) connCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.conns
}

// spotFakeResult builds the push result of a subscribed key.
func spotFakeResult(channel string, payload []string) any {
	var pair string = payload[0]
	switch channel {
	case chanTickers:
		return map[string]any{"currency_pair": pair, "last": "1", "lowest_ask": "1.1", "highest_bid": "0.9"}
	case chanOrders:
		return []map[string]any{{"id": "1", "currency_pair": pair, "side": "buy", "amount": "1", "price": "1",
			"left": "1", "filled_total": "0", "finish_as": "open"}}
	default:
		return []any{}
	}
}

func (v *spotFakeVenue) serve(w http.ResponseWriter, r *http.Request) {
	var c *websocket.Conn
	var err error
	c, err = testUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.Close() }()
	v.mu.Lock()
	v.conns++
	v.mu.Unlock()

	var writeMu sync.Mutex
	var write = func(msg any) {
		var raw []byte
		raw, _ = json.Marshal(msg)
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = c.WriteMessage(websocket.TextMessage, raw)
	}

	var keysMu sync.Mutex
	var keys map[string]spotFakeRequest = make(map[string]spotFakeRequest)
	var done chan struct{} = make(chan struct{})
	defer close(done)

	go func() {
		var ticker *time.Ticker = time.NewTicker(spotPushPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}
			keysMu.Lock()
			var list []spotFakeRequest = make([]spotFakeRequest, 0, len(keys))
			var req spotFakeRequest
			for _, req = range keys {
				list = append(list, req)
			}
			keysMu.Unlock()
			var i int
			for i = 0; i < len(list); i++ {
				write(map[string]any{
					"time": time.Now().Unix(), "channel": list[i].Channel, "event": "update",
					"result": spotFakeResult(list[i].Channel, list[i].Payload),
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
		var req spotFakeRequest
		if json.Unmarshal(raw, &req) != nil || len(req.Payload) == 0 {
			continue // pings carry no payload
		}
		var key string = req.Channel + "|" + strings.Join(req.Payload, ",")
		keysMu.Lock()
		switch req.Event {
		case "subscribe":
			keys[key] = req
		case "unsubscribe":
			delete(keys, key)
		}
		keysMu.Unlock()
		write(map[string]any{"time": time.Now().Unix(), "channel": req.Channel, "event": req.Event,
			"result": map[string]any{"status": "success"}})
	}
}

// newPrivateSpotStreamTestClient builds a Client with credentials (private
// channels need a signer) and a small reconnect backoff.
func newPrivateSpotStreamTestClient(t *testing.T, wsEndpoint string) *Client {
	t.Helper()
	var parent *gate.Client
	var err error
	parent, err = gate.NewClient(gate.Config{
		APIKey:    "test-key",
		SecretKey: "test-secret",
		WS: gate.WsConfig{
			SpotURL:                 wsEndpoint,
			ReconnectInitialBackoff: 20 * time.Millisecond,
			ReconnectMaxBackoff:     50 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("gate.NewClient: %v", err)
	}
	return NewClient(parent)
}

// spotWaitCond waits until cond holds.
func spotWaitCond(cond func() bool) bool {
	var deadline time.Time = time.Now().Add(spotWait)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// spotWaitAbove waits until counter exceeds above.
func spotWaitAbove(counter *atomic.Int64, above int64) bool {
	return spotWaitCond(func() bool { return counter.Load() > above })
}

func TestSpotStream_Reconnect_RedialsResubscribesAndFiresReset(t *testing.T) {
	var venue *spotFakeVenue = newSpotFakeVenue(t)
	var sp *Client = newPrivateSpotStreamTestClient(t, wsURL(venue.srv.URL))
	defer func() { _ = sp.Stream().Close() }()

	var ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	var tickers, orders, resets atomic.Int64

	if err := sp.Stream().WatchTickers(ctx, "BTC_USDT", func(types.Ticker) { tickers.Add(1) }, nil); err != nil {
		t.Fatalf("WatchTickers: %v", err)
	}
	// The socket is up before the order subscription is registered: the hook
	// must not fire for the initial subscribe.
	if !spotWaitAbove(&tickers, 0) {
		t.Fatal("tickers got no push")
	}
	var lastPair atomic.Value
	if err := sp.Stream().WatchOrdersWithReset(ctx, "BTC_USDT", func(batch []types.OrderInfo) {
		orders.Add(1)
		lastPair.Store(batch[0].CurrencyPair)
	}, nil, func() { resets.Add(1) }); err != nil {
		t.Fatalf("WatchOrdersWithReset: %v", err)
	}
	if !spotWaitAbove(&orders, 0) {
		t.Fatal("orders got no push")
	}
	if pair, _ := lastPair.Load().(string); pair != "BTC_USDT" {
		t.Fatalf("order push pair = %q, want BTC_USDT", pair)
	}
	if resets.Load() != 0 {
		t.Fatalf("reset hook fired %d times on an already open socket, want 0", resets.Load())
	}

	if err := sp.Stream().Reconnect("test: silent private stream"); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	if !spotWaitCond(func() bool { return venue.connCount() == 2 }) {
		t.Fatalf("socket was not redialled: %d connections, want 2", venue.connCount())
	}
	if !spotWaitCond(func() bool { return resets.Load() == 1 }) {
		t.Fatalf("reset hook fired %d times after the reconnect, want 1", resets.Load())
	}
	var tickersAfter, ordersAfter int64 = tickers.Load(), orders.Load()
	if !spotWaitAbove(&tickers, tickersAfter+2) || !spotWaitAbove(&orders, ordersAfter+2) {
		t.Fatalf("streams did not resume after the reconnect: tickers %d→%d orders %d→%d",
			tickersAfter, tickers.Load(), ordersAfter, orders.Load())
	}
	time.Sleep(5 * spotPushPeriod)
	if venue.connCount() != 2 || resets.Load() != 1 {
		t.Fatalf("after settling: %d connections (want 2), %d resets (want 1)", venue.connCount(), resets.Load())
	}
}

// WatchOrders keeps its contract: it is WatchOrdersWithReset without a hook.
func TestSpotStream_WatchOrders_ReceivesWithoutHook(t *testing.T) {
	var venue *spotFakeVenue = newSpotFakeVenue(t)
	var sp *Client = newPrivateSpotStreamTestClient(t, wsURL(venue.srv.URL))
	defer func() { _ = sp.Stream().Close() }()

	var ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	var orders atomic.Int64
	if err := sp.Stream().WatchOrders(ctx, "BTC_USDT", func([]types.OrderInfo) { orders.Add(1) }, nil); err != nil {
		t.Fatalf("WatchOrders: %v", err)
	}
	if !spotWaitAbove(&orders, 0) {
		t.Fatal("orders got no push")
	}
	if err := sp.Stream().Reconnect("test"); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	var ordersAfter int64 = orders.Load()
	if !spotWaitCond(func() bool { return venue.connCount() == 2 }) || !spotWaitAbove(&orders, ordersAfter+2) {
		t.Fatalf("orders did not resume after the reconnect (%d connections)", venue.connCount())
	}
}

func TestSpotStream_Reconnect_BeforeAnyWatchAndAfterClose(t *testing.T) {
	var sp *Client = newStreamTestClient(t, "ws://127.0.0.1:1")
	if err := sp.Stream().Reconnect("nothing to drop"); err != nil {
		t.Fatalf("Reconnect before any Watch*: %v, want nil", err)
	}
	if err := sp.Stream().Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sp.Stream().Reconnect("closed"); err == nil {
		t.Fatal("Reconnect after Close: nil, want an error")
	}
}
