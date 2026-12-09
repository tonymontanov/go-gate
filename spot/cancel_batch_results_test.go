/*
FILE: spot/cancel_batch_results_test.go

DESCRIPTION:
Contract tests of TradingClient.CancelBatchOrdersWithResults against an
httptest.Server: the body ({currency_pair, id} items, invalid rows left out),
answer rows matched by id or text regardless of their order, a missing answer
row, a rejected row with its label, the id map dropped only for succeeded rows,
and the whole request failing.
*/

package spot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	gate "github.com/tonymontanov/go-gate/v2"
	"github.com/tonymontanov/go-gate/v2/spot/types"
)

type spotCancelItem struct {
	CurrencyPair string `json:"currency_pair"`
	ID           string `json:"id"`
}

func spotCancelBatchServer(t *testing.T, status int, body string, gotBody *[]spotCancelItem) *httptest.Server {
	t.Helper()
	var srv *httptest.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/spot/cancel_batch_orders" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var raw []byte
		raw, _ = io.ReadAll(r.Body)
		if gotBody != nil {
			if err := json.Unmarshal(raw, gotBody); err != nil {
				t.Errorf("decode body: %v (raw=%s)", err, raw)
			}
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func spotCancelBatchRequests() []types.CancelOrderRequest {
	return []types.CancelOrderRequest{
		{CurrencyPair: "BTC_USDT", OrderID: "101"},
		{CurrencyPair: "BTC_USDT", ClientOrderID: "abc"},
		{CurrencyPair: "BTC_USDT", OrderID: "103"},
		{OrderID: "104"},
		{CurrencyPair: "BTC_USDT"},
	}
}

func TestSpotCancelBatchOrdersWithResults_RowsMatchedByIDOrText(t *testing.T) {
	var gotBody []spotCancelItem
	// The row of "t-abc" carries the numeric id and the text; no row for 103.
	var srv *httptest.Server = spotCancelBatchServer(t, http.StatusOK,
		`[{"id":"202","text":"t-abc","currency_pair":"BTC_USDT","succeeded":true},`+
			`{"id":"101","currency_pair":"BTC_USDT","succeeded":false,"label":"ORDER_NOT_FOUND","message":"order not found"}]`, &gotBody)
	var sp *Client = newSpotTestClient(t, srv.URL)
	sp.Trading().rememberMapping("t-abc", "202", 1)
	sp.Trading().rememberMapping("t-x101", "101", 1)

	var results []types.CancelBatchResult
	var err error
	results, err = sp.Trading().CancelBatchOrdersWithResults(context.Background(), spotCancelBatchRequests())
	if err != nil {
		t.Fatalf("CancelBatchOrdersWithResults: %v", err)
	}
	if len(gotBody) != 3 || gotBody[0].ID != "101" || gotBody[1].ID != "t-abc" || gotBody[2].ID != "103" ||
		gotBody[1].CurrencyPair != "BTC_USDT" {
		t.Fatalf("body = %+v", gotBody)
	}
	var ge *gate.Error
	if results[0].Status != gate.BatchRowRejected || results[0].Label != "ORDER_NOT_FOUND" ||
		!errors.As(results[0].Err, &ge) || ge.HTTPStatus != 0 {
		t.Fatalf("row 0: %+v", results[0])
	}
	if results[1].Status != gate.BatchRowSucceeded || results[1].ID != "t-abc" || results[1].AnswerID != "202" {
		t.Fatalf("row 1: %+v", results[1])
	}
	if results[2].Status != gate.BatchRowNoAnswer || results[2].Err != nil {
		t.Fatalf("row 2: %+v", results[2])
	}
	if results[3].Status != gate.BatchRowNotSent || results[4].Status != gate.BatchRowNotSent ||
		!gate.IsInvalidRequest(results[3].Err) || !gate.IsInvalidRequest(results[4].Err) {
		t.Fatalf("rows 3/4: %+v / %+v", results[3], results[4])
	}
	var ok bool
	if _, ok = sp.Trading().clOrdToOrd["t-abc"]; ok {
		t.Fatal("id map entry of the cancelled order must be dropped")
	}
	if _, ok = sp.Trading().clOrdToOrd["t-x101"]; !ok {
		t.Fatal("id map entry of a rejected row must be kept")
	}
}

func TestSpotCancelBatchOrdersWithResults_RequestFailure(t *testing.T) {
	var srv *httptest.Server = spotCancelBatchServer(t, http.StatusTooManyRequests,
		`{"label":"TOO_MANY_REQUESTS","message":"slow down"}`, nil)
	var sp *Client = newSpotTestClient(t, srv.URL)
	var results []types.CancelBatchResult
	var err error
	results, err = sp.Trading().CancelBatchOrdersWithResults(context.Background(), spotCancelBatchRequests())
	var ge *gate.Error
	if !errors.As(err, &ge) || ge.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("err = %v", err)
	}
	var j int
	for j = 0; j < 3; j++ {
		if results[j].Status != gate.BatchRowNoAnswer || results[j].Err != err {
			t.Fatalf("row %d: %+v", j, results[j])
		}
	}
	if results[3].Status != gate.BatchRowNotSent || results[4].Status != gate.BatchRowNotSent {
		t.Fatalf("rows 3/4: %+v / %+v", results[3], results[4])
	}
}
