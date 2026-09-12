/*
FILE: futures/stream_test.go

DESCRIPTION:
WebSocket integration tests for the futures StreamClient against a local
gorilla/websocket server (httptest). They verify the subscribe message format
(channel + payload), end-to-end dispatch, and — critically — that the
case-distinct book_ticker keys b/B/a/A are decoded correctly (bid vs ask price
and size are not aliased). Private streams: futures.usertrades dispatch with the
[user_id, contract] payload and number-or-string tolerance, the WS-shaped
futures.orders push (numeric prices), and the WatchOrdersWithReset hook firing
before the first push after a reconnect. No external network.
*/

package futures

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	gate "github.com/tonymontanov/go-gate/v2"
	"github.com/tonymontanov/go-gate/v2/futures/types"
	"github.com/tonymontanov/go-gate/v2/internal/codec"
)

var testUpgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

// wsTestServer upgrades to WS, captures the first subscribe message into subCh,
// then pushes each frame in pushes. It keeps reading (draining pings) until the
// client disconnects.
func wsTestServer(subCh chan<- string, pushes ...string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var conn *websocket.Conn
		var err error
		conn, err = testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			var _, msg, rerr = conn.ReadMessage()
			if rerr != nil {
				return
			}
			if bytes.Contains(msg, []byte(`"event":"subscribe"`)) {
				select {
				case subCh <- string(msg):
				default:
				}
				var i int
				for i = 0; i < len(pushes); i++ {
					if werr := conn.WriteMessage(websocket.TextMessage, []byte(pushes[i])); werr != nil {
						return
					}
				}
			}
		}
	}))
}

func wsURL(httpURL string) string {
	return "ws" + strings.TrimPrefix(httpURL, "http")
}

func newStreamTestClient(t *testing.T, wsEndpoint string) *Client {
	t.Helper()
	var parent *gate.Client
	var err error
	parent, err = gate.NewClient(gate.Config{
		Settle: "usdt",
		WS:     gate.WsConfig{FuturesURL: wsEndpoint},
	})
	if err != nil {
		t.Fatalf("gate.NewClient: %v", err)
	}
	return NewClient(parent)
}

// newStreamTestClientREST builds a Client pointed at both a WS endpoint and a
// REST base URL (the order-book stream primes from REST).
func newStreamTestClientREST(t *testing.T, wsEndpoint, restBase string) *Client {
	t.Helper()
	var parent *gate.Client
	var err error
	parent, err = gate.NewClient(gate.Config{
		Settle: "usdt",
		REST:   gate.RestConfig{BaseURL: restBase},
		WS:     gate.WsConfig{FuturesURL: wsEndpoint},
	})
	if err != nil {
		t.Fatalf("gate.NewClient: %v", err)
	}
	return NewClient(parent)
}

// TestWatchOrderBook_PrimesAndAppliesDelta exercises the full incremental path:
// REST snapshot prime + a buffered order_book_update delta applied via the engine.
func TestWatchOrderBook_PrimesAndAppliesDelta(t *testing.T) {
	// REST snapshot: id=100, two levels per side (sizes in contracts).
	var restSrv *httptest.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":100,"current":1700000000.5,"update":1700000000.4,` +
			`"asks":[{"p":"30001","s":5},{"p":"30002","s":7}],` +
			`"bids":[{"p":"30000","s":3},{"p":"29999","s":9}]}`))
	}))
	defer restSrv.Close()

	// WS delta: U=u=101 — update top bid to 50, delete best ask (s:0).
	var subCh chan string = make(chan string, 1)
	var push string = `{"time":1700000000,"channel":"futures.order_book_update","event":"update",` +
		`"result":{"t":1700000000600,"s":"BTC_USDT","U":101,"u":101,` +
		`"b":[{"p":"30000","s":50}],"a":[{"p":"30001","s":0}]}}`
	var wsSrv *httptest.Server = wsTestServer(subCh, push)
	defer wsSrv.Close()

	var fut *Client = newStreamTestClientREST(t, wsURL(wsSrv.URL), restSrv.URL)
	defer func() { _ = fut.Stream().Close() }()

	var ctx, cancel = context.WithCancel(context.Background())
	defer cancel()

	var got chan types.OrderBook = make(chan types.OrderBook, 4)
	var err error
	err = fut.Stream().WatchOrderBook(ctx, "BTC_USDT", "100ms", 10, func(ob types.OrderBook) {
		select {
		case got <- ob:
		default:
		}
	}, func(error) {})
	if err != nil {
		t.Fatalf("WatchOrderBook: %v", err)
	}

	// Subscribe format: channel + [contract, interval, level].
	select {
	case sub := <-subCh:
		if !strings.Contains(sub, `"channel":"futures.order_book_update"`) ||
			!strings.Contains(sub, `"BTC_USDT"`) || !strings.Contains(sub, `"100ms"`) {
			t.Fatalf("unexpected subscribe message: %s", sub)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("server did not receive subscribe")
	}

	// The book is delivered progressively: depending on whether the REST snapshot
	// or the WS delta lands first, the handler may receive the snapshot-only book
	// (id=100) before the post-delta book (id=101). Wait for the delta-applied one.
	var deadline = time.After(3 * time.Second)
	for {
		select {
		case ob := <-got:
			if ob.ID != 101 {
				continue // snapshot-only book; keep waiting for the delta-applied one
			}
			if len(ob.Bids) == 0 || !ob.Bids[0].Price.Equal(mustDec("30000")) || !ob.Bids[0].Size.Equal(mustDec("50")) {
				t.Fatalf("top bid = %+v, want 30000@50", ob.Bids)
			}
			if len(ob.Asks) == 0 || !ob.Asks[0].Price.Equal(mustDec("30002")) {
				t.Fatalf("best ask = %+v, want 30002 (30001 deleted)", ob.Asks)
			}
			return
		case <-deadline:
			t.Fatalf("post-delta order book (id=101) not delivered")
		}
	}
}

func TestWatchBookTicker_DispatchAndCaseSensitiveDecode(t *testing.T) {
	var subCh chan string = make(chan string, 1)
	var push string = `{"time":1700000000,"channel":"futures.book_ticker","event":"update",` +
		`"result":{"t":1700000000500,"u":42,"s":"BTC_USDT","b":"30000.1","B":5,"a":"30001.2","A":7}}`
	var srv *httptest.Server = wsTestServer(subCh, push)
	defer srv.Close()

	var fut *Client = newStreamTestClient(t, wsURL(srv.URL))
	defer func() { _ = fut.Stream().Close() }()

	var ctx, cancel = context.WithCancel(context.Background())
	defer cancel()

	var got chan types.BookTicker = make(chan types.BookTicker, 1)
	var err error
	err = fut.Stream().WatchBookTicker(ctx, "BTC_USDT", func(bt types.BookTicker) {
		select {
		case got <- bt:
		default:
		}
	}, func(error) {})
	if err != nil {
		t.Fatalf("WatchBookTicker: %v", err)
	}

	// Subscribe message format.
	select {
	case sub := <-subCh:
		if !strings.Contains(sub, `"channel":"futures.book_ticker"`) || !strings.Contains(sub, `"BTC_USDT"`) {
			t.Fatalf("unexpected subscribe message: %s", sub)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("server did not receive subscribe")
	}

	// Dispatched BBO with correctly de-aliased b/B/a/A.
	select {
	case bt := <-got:
		if bt.Contract != "BTC_USDT" || bt.UpdateID != 42 || bt.Ts != 1700000000500 {
			t.Fatalf("meta mismatch: %+v", bt)
		}
		if !bt.BidPrice.Equal(mustDec("30000.1")) || !bt.BidSize.Equal(mustDec("5")) {
			t.Fatalf("bid mismatch: %s / %s", bt.BidPrice, bt.BidSize)
		}
		if !bt.AskPrice.Equal(mustDec("30001.2")) || !bt.AskSize.Equal(mustDec("7")) {
			t.Fatalf("ask mismatch: %s / %s", bt.AskPrice, bt.AskSize)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("handler not invoked")
	}
}

func TestWatchTrades_Dispatch(t *testing.T) {
	var subCh chan string = make(chan string, 1)
	var push string = `{"time":1700000000,"channel":"futures.trades","event":"update",` +
		`"result":[{"id":1,"create_time_ms":1700000000500,"contract":"BTC_USDT","size":-3,"price":"30000"}]}`
	var srv *httptest.Server = wsTestServer(subCh, push)
	defer srv.Close()

	var fut *Client = newStreamTestClient(t, wsURL(srv.URL))
	defer func() { _ = fut.Stream().Close() }()
	var ctx, cancel = context.WithCancel(context.Background())
	defer cancel()

	var got chan types.PublicTrade = make(chan types.PublicTrade, 1)
	if err := fut.Stream().WatchTrades(ctx, "BTC_USDT", func(tr types.PublicTrade) {
		select {
		case got <- tr:
		default:
		}
	}, func(error) {}); err != nil {
		t.Fatalf("WatchTrades: %v", err)
	}

	select {
	case tr := <-got:
		if tr.Side != types.SideTypeSell || !tr.Size.Equal(mustDec("3")) || !tr.Price.Equal(mustDec("30000")) {
			t.Fatalf("trade mismatch: %+v", tr)
		}
		if tr.Ts != 1700000000500 {
			t.Fatalf("ts: %d", tr.Ts)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("trade handler not invoked")
	}
}

func TestWatchPositions_RequiresCredentials(t *testing.T) {
	var fut *Client = newStreamTestClient(t, "ws://127.0.0.1:0")
	defer func() { _ = fut.Stream().Close() }()

	var gotErr error
	var err error
	err = fut.Stream().WatchPositions(context.Background(), "BTC_USDT",
		func([]types.PositionInfo) {}, func(e error) { gotErr = e })
	if err == nil || !gate.IsAuth(err) {
		t.Fatalf("expected auth error without credentials, got %v", err)
	}
	if gotErr == nil {
		t.Fatalf("errHandler should have been invoked")
	}
}

// ---- private streams: usertrades + orders reset hook -----------------------

// newPrivateStreamTestClient builds a Client with credentials (private channels
// need a signer), a REST base URL (lazy user-id lookup) and a WS endpoint. Small
// reconnect backoff keeps the reconnect test fast.
func newPrivateStreamTestClient(t *testing.T, wsEndpoint, restBase string) *Client {
	t.Helper()
	var parent *gate.Client
	var err error
	parent, err = gate.NewClient(gate.Config{
		APIKey:    "test-key",
		SecretKey: "test-secret",
		Settle:    "usdt",
		REST:      gate.RestConfig{BaseURL: restBase},
		WS: gate.WsConfig{
			FuturesURL:              wsEndpoint,
			ReconnectInitialBackoff: 20 * time.Millisecond,
			ReconnectMaxBackoff:     50 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("gate.NewClient: %v", err)
	}
	return NewClient(parent)
}

// accountsRESTServer answers GET /futures/usdt/accounts with the given user id
// (the only REST call the private stream setup makes).
func accountsRESTServer(t *testing.T, userID int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/futures/usdt/accounts" {
			t.Errorf("unexpected REST path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"user":` + strconv.FormatInt(userID, 10) + `,"currency":"USDT","total":"100"}`))
	}))
}

// userTradesPush — a futures.usertrades push in the documented shape (string
// ids, numeric fee/point_fee, string price); the second element belongs to
// another contract and must be filtered out.
const userTradesPush = `{"time":1543205083,"time_ms":1543205083123,"channel":"futures.usertrades","event":"update","error":null,` +
	`"result":[{"id":"3335259","create_time":1628736848,"create_time_ms":1628736848321,"contract":"BTC_USDT","order_id":"4883",` +
	`"size":-3,"price":"30001.5","role":"maker","text":"t-abc","fee":-0.0001,"point_fee":0},` +
	`{"id":"3335260","create_time":1628736848,"create_time_ms":1628736848322,"contract":"ETH_USDT","order_id":"4884",` +
	`"size":1,"price":"2000","role":"taker","text":"t-eth","fee":0.0002,"point_fee":0}]}`

func TestWatchUserTrades_DispatchAndSubscribePayload(t *testing.T) {
	var restSrv *httptest.Server = accountsRESTServer(t, 12345)
	defer restSrv.Close()
	var subCh chan string = make(chan string, 1)
	var wsSrv *httptest.Server = wsTestServer(subCh, userTradesPush)
	defer wsSrv.Close()

	var fut *Client = newPrivateStreamTestClient(t, wsURL(wsSrv.URL), restSrv.URL)
	defer func() { _ = fut.Stream().Close() }()
	var ctx, cancel = context.WithCancel(context.Background())
	defer cancel()

	var got chan []types.UserTrade = make(chan []types.UserTrade, 1)
	var err error
	err = fut.Stream().WatchUserTrades(ctx, "BTC_USDT", func(trades []types.UserTrade) {
		select {
		case got <- trades:
		default:
		}
	}, func(e error) { t.Errorf("errHandler: %v", e) })
	if err != nil {
		t.Fatalf("WatchUserTrades: %v", err)
	}

	// Subscribe format: private channel + [user_id, contract] + auth block.
	select {
	case sub := <-subCh:
		if !strings.Contains(sub, `"channel":"futures.usertrades"`) ||
			!strings.Contains(sub, `"payload":["12345","BTC_USDT"]`) ||
			!strings.Contains(sub, `"auth":{"method":"api_key"`) {
			t.Fatalf("unexpected subscribe message: %s", sub)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("server did not receive subscribe")
	}

	select {
	case trades := <-got:
		if len(trades) != 1 {
			t.Fatalf("trades = %d, want 1 (ETH_USDT filtered out)", len(trades))
		}
		var tr types.UserTrade = trades[0]
		if tr.ID != 3335259 || tr.OrderID != "4883" || tr.Contract != "BTC_USDT" || tr.Text != "t-abc" {
			t.Fatalf("ids/meta mismatch: %+v", tr)
		}
		if tr.Side != types.SideTypeSell || !tr.Size.Equal(mustDec("3")) || !tr.Price.Equal(mustDec("30001.5")) {
			t.Fatalf("side/size/price mismatch: %+v", tr)
		}
		if tr.Role != "maker" || !tr.Fee.Equal(mustDec("-0.0001")) || !tr.PointFee.IsZero() {
			t.Fatalf("role/fee mismatch: %+v", tr)
		}
		if tr.Ts != 1628736848321 {
			t.Fatalf("ts: %d", tr.Ts)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("usertrades handler not invoked")
	}
}

func TestWatchUserTrades_RequiresCredentials(t *testing.T) {
	var fut *Client = newStreamTestClient(t, "ws://127.0.0.1:0")
	defer func() { _ = fut.Stream().Close() }()

	var gotErr error
	var err error
	err = fut.Stream().WatchUserTrades(context.Background(), "BTC_USDT",
		func([]types.UserTrade) {}, func(e error) { gotErr = e })
	if err == nil || !gate.IsAuth(err) {
		t.Fatalf("expected auth error without credentials, got %v", err)
	}
	if gotErr == nil {
		t.Fatalf("errHandler should have been invoked")
	}
}

// The wire decoder must accept the number-or-string forms for ids, price and
// fees (Gate is inconsistent about quoting between REST and WS pushes).
func TestUserTradePush_DecodesNumberAndStringForms(t *testing.T) {
	var pushes []userTradePush
	var raw string = `[{"id":3335259,"create_time_ms":"1628736848321.5","contract":"BTC_USDT","order_id":4883,` +
		`"size":2,"price":30001.5,"role":"taker","text":"t-x","fee":"0.0003","point_fee":"0.1"}]`
	if err := codec.Unmarshal([]byte(raw), &pushes); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(pushes) != 1 {
		t.Fatalf("pushes = %d", len(pushes))
	}
	var tr types.UserTrade = pushes[0].toUserTrade()
	if tr.ID != 3335259 || tr.OrderID != "4883" {
		t.Fatalf("numeric ids: %+v", tr)
	}
	if tr.Side != types.SideTypeBuy || !tr.Size.Equal(mustDec("2")) || !tr.Price.Equal(mustDec("30001.5")) {
		t.Fatalf("side/size/price: %+v", tr)
	}
	if !tr.Fee.Equal(mustDec("0.0003")) || !tr.PointFee.Equal(mustDec("0.1")) || tr.Ts != 1628736848321 {
		t.Fatalf("fee/ts: %+v", tr)
	}
}

// ordersPushWS — a futures.orders push in the documented WS shape: price and
// fill_price are BARE NUMBERS (REST quotes them), update_time_ms present.
const ordersPushWS = `{"time":1541505434,"time_ms":1541505434123,"channel":"futures.orders","event":"update",` +
	`"result":[{"contract":"BTC_USDT","create_time":1628736847,"create_time_ms":1628736847325,"fill_price":40000.4,` +
	`"finish_as":"filled","finish_time":1628736848,"finish_time_ms":1628736848321,"iceberg":0,"id":4872460,"is_close":false,` +
	`"is_liq":false,"is_reduce_only":false,"left":0,"mkfr":-0.00025,"price":40000.4,"refr":0,"refu":0,"size":1,` +
	`"status":"finished","text":"t-abc","tif":"gtc","tkfr":0.0005,"user":"110xxxxx","update_time":1628736848,` +
	`"update_time_ms":1628736848321,"update_id":1,"biz_info":"-","amend_text":"-","stp_id":0,"stp_act":"-"}]}`

// The shared order payload must decode the WS push (numeric prices) as well as
// the REST body (quoted prices) and expose update_time_ms.
func TestFuturesOrderPayload_DecodesWSNumericPrices(t *testing.T) {
	var env struct {
		Result []futuresOrderPayload `json:"result"`
	}
	if err := codec.Unmarshal([]byte(ordersPushWS), &env); err != nil {
		t.Fatalf("Unmarshal WS push: %v", err)
	}
	if len(env.Result) != 1 {
		t.Fatalf("result = %d", len(env.Result))
	}
	var info types.OrderInfo = orderInfoFromPayload(&env.Result[0], nil)
	if !info.Price.Equal(mustDec("40000.4")) || !info.FillPrice.Equal(mustDec("40000.4")) {
		t.Fatalf("numeric prices: %s / %s", info.Price, info.FillPrice)
	}
	if info.OrderID != "4872460" || info.Status != types.OrderStatusFinished || info.FinishAs != "filled" {
		t.Fatalf("meta: %+v", info)
	}
	if info.UpdatedAtMs != 1628736848321 || info.FinishedAtMs != 1628736848321 || info.CreatedAtMs != 1628736847325 {
		t.Fatalf("times: created=%d updated=%d finished=%d", info.CreatedAtMs, info.UpdatedAtMs, info.FinishedAtMs)
	}

	var restOnly futuresOrderPayload
	if err := codec.Unmarshal([]byte(`{"id":1,"contract":"BTC_USDT","size":3,"left":3,"price":"30000","fill_price":"0"}`), &restOnly); err != nil {
		t.Fatalf("Unmarshal REST body: %v", err)
	}
	if !orderInfoFromPayload(&restOnly, nil).Price.Equal(mustDec("30000")) {
		t.Fatalf("quoted price lost")
	}
}

// wsDropThenPushServer drops the FIRST connection right after its subscribe and,
// on the second connection, answers the subscribe with the given pushes — the
// SDK's reconnect + resubscribe path.
func wsDropThenPushServer(pushes ...string) *httptest.Server {
	var mu sync.Mutex
	var connections int
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var conn *websocket.Conn
		var err error
		conn, err = testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		mu.Lock()
		connections++
		var n int = connections
		mu.Unlock()
		for {
			var _, msg, rerr = conn.ReadMessage()
			if rerr != nil {
				return
			}
			if !bytes.Contains(msg, []byte(`"event":"subscribe"`)) {
				continue
			}
			if n == 1 {
				return // drop the first connection: forces a reconnect
			}
			var i int
			for i = 0; i < len(pushes); i++ {
				if werr := conn.WriteMessage(websocket.TextMessage, []byte(pushes[i])); werr != nil {
					return
				}
			}
		}
	}))
}

// onReset must run on every (re)connect BEFORE the first push of that socket
// reaches the handler: the sequence recorded across the drop/reconnect is
// reset … reset, push — never push before the last reset.
func TestWatchOrdersWithReset_ResetPrecedesPushAfterReconnect(t *testing.T) {
	var restSrv *httptest.Server = accountsRESTServer(t, 777)
	defer restSrv.Close()
	var wsSrv *httptest.Server = wsDropThenPushServer(ordersPushWS)
	defer wsSrv.Close()

	var fut *Client = newPrivateStreamTestClient(t, wsURL(wsSrv.URL), restSrv.URL)
	defer func() { _ = fut.Stream().Close() }()
	var ctx, cancel = context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var sequence []string
	var pushed chan types.OrderInfo = make(chan types.OrderInfo, 1)
	var err error
	err = fut.Stream().WatchOrdersWithReset(ctx, "BTC_USDT", func(orders []types.OrderInfo) {
		mu.Lock()
		sequence = append(sequence, "push")
		mu.Unlock()
		select {
		case pushed <- orders[0]:
		default:
		}
	}, func(e error) { t.Errorf("errHandler: %v", e) }, func() {
		mu.Lock()
		sequence = append(sequence, "reset")
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("WatchOrdersWithReset: %v", err)
	}

	var order types.OrderInfo
	select {
	case order = <-pushed:
	case <-time.After(5 * time.Second):
		t.Fatalf("orders handler not invoked after reconnect")
	}
	if !order.Price.Equal(mustDec("40000.4")) || order.OrderID != "4872460" {
		t.Fatalf("order after reconnect: %+v", order)
	}

	mu.Lock()
	var seq []string = append([]string(nil), sequence...)
	mu.Unlock()
	var resets int
	var pushIdx int = -1
	var lastResetIdx int = -1
	var i int
	for i = 0; i < len(seq); i++ {
		if seq[i] == "reset" {
			resets++
			if pushIdx < 0 {
				lastResetIdx = i
			}
		} else if pushIdx < 0 {
			pushIdx = i
		}
	}
	// One reset per connect: the dropped first connection and the successful
	// second one (the first is skipped only if the socket dialled before the
	// subscription was registered — then the reconnect still yields one).
	if resets < 1 || pushIdx < 0 || lastResetIdx < 0 || lastResetIdx > pushIdx {
		t.Fatalf("sequence = %v, want reset(s) before the first push", seq)
	}
}
