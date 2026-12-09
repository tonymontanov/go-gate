/*
FILE: futures/cancel_batch_results_test.go

DESCRIPTION:
Contract tests of TradingClient.CancelBatchOrdersWithResults against an
httptest.Server: the body (array of ids, an invalid row left out), answer rows
matched by id regardless of their order, a missing answer row, a rejected row
with its label, the id map dropped only for succeeded rows, and the whole
request failing (5xx, 4xx with a label, unparsable body).
*/

package futures

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	gate "github.com/tonymontanov/go-gate/v2"
	"github.com/tonymontanov/go-gate/v2/futures/types"
)

// cancelBatchServer answers POST batch_cancel_orders with status / body and
// records the decoded body.
func cancelBatchServer(t *testing.T, status int, body string, gotBody *[]string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/futures/usdt/batch_cancel_orders" {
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

func cancelBatchRequests() []types.CancelOrderRequest {
	return []types.CancelOrderRequest{
		{Contract: "BTC_USDT", OrderID: "101"},
		{Contract: "BTC_USDT", OrderID: "102"},
		{Contract: "BTC_USDT", ClientOrderID: "abc"},
		{Contract: "BTC_USDT"},
	}
}

func TestCancelBatchOrdersWithResults_RowsMatchedByID(t *testing.T) {
	var gotBody []string
	// Rows out of order; no row for "t-abc".
	var srv *httptest.Server = cancelBatchServer(t, http.StatusOK,
		`[{"id":"102","succeeded":false,"label":"ORDER_NOT_FOUND","message":"order not found"},{"id":"101","succeeded":true}]`, &gotBody)
	var fut *Client = newFuturesTestClient(t, srv.URL)
	fut.Trading().rememberMapping("t-x101", "101", 1)
	fut.Trading().rememberMapping("t-x102", "102", 1)

	var results []types.CancelBatchResult
	var err error
	results, err = fut.Trading().CancelBatchOrdersWithResults(context.Background(), cancelBatchRequests())
	if err != nil {
		t.Fatalf("CancelBatchOrdersWithResults: %v", err)
	}
	if !reflect.DeepEqual(gotBody, []string{"101", "102", "t-abc"}) {
		t.Fatalf("body = %v, want the three valid ids", gotBody)
	}
	if len(results) != 4 {
		t.Fatalf("results = %d, want 4", len(results))
	}
	if results[0].Status != gate.BatchRowSucceeded || results[0].ID != "101" || results[0].AnswerID != "101" || results[0].Err != nil {
		t.Fatalf("row 0: %+v", results[0])
	}
	var ge *gate.Error
	if results[1].Status != gate.BatchRowRejected || results[1].Label != "ORDER_NOT_FOUND" || results[1].Message != "order not found" ||
		!errors.As(results[1].Err, &ge) || ge.Label != "ORDER_NOT_FOUND" || ge.HTTPStatus != 0 {
		t.Fatalf("row 1: %+v", results[1])
	}
	if results[2].Status != gate.BatchRowNoAnswer || results[2].ID != "t-abc" || results[2].Err != nil || results[2].AnswerID != "" {
		t.Fatalf("row 2: %+v", results[2])
	}
	if results[3].Status != gate.BatchRowNotSent || results[3].ID != "" || !gate.IsInvalidRequest(results[3].Err) {
		t.Fatalf("row 3: %+v", results[3])
	}
	var ok bool
	if _, ok = fut.Trading().clOrdToOrd["t-x101"]; ok {
		t.Fatal("id map entry of the cancelled order must be dropped")
	}
	if _, ok = fut.Trading().clOrdToOrd["t-x102"]; !ok {
		t.Fatal("id map entry of a rejected row must be kept")
	}
}

func TestCancelBatchOrdersWithResults_KeylessRowsByPosition(t *testing.T) {
	var srv *httptest.Server = cancelBatchServer(t, http.StatusOK,
		`[{"id":"101","succeeded":true},{"succeeded":false,"label":"ORDER_NOT_FOUND"}]`, nil)
	var fut *Client = newFuturesTestClient(t, srv.URL)
	var results []types.CancelBatchResult
	var err error
	results, err = fut.Trading().CancelBatchOrdersWithResults(context.Background(), []types.CancelOrderRequest{
		{Contract: "BTC_USDT", OrderID: "101"},
		{Contract: "BTC_USDT", OrderID: "102"},
	})
	if err != nil {
		t.Fatalf("CancelBatchOrdersWithResults: %v", err)
	}
	if results[1].Status != gate.BatchRowRejected || !results[1].ByPosition || results[1].Label != "ORDER_NOT_FOUND" {
		t.Fatalf("keyless row: %+v", results[1])
	}
}

func TestCancelBatchOrdersWithResults_RequestFailure(t *testing.T) {
	var cases = []struct {
		name   string
		status int
		body   string
		check  func(t *testing.T, err error)
	}{
		{"5xx", http.StatusBadGateway, `<html>bad gateway</html>`, func(t *testing.T, err error) {
			if err == nil {
				t.Fatal("want an error")
			}
		}},
		{"4xx with a label", http.StatusBadRequest, `{"label":"INVALID_PARAM_VALUE","message":"bad"}`, func(t *testing.T, err error) {
			var ge *gate.Error
			if !errors.As(err, &ge) || ge.Label != "INVALID_PARAM_VALUE" || ge.HTTPStatus != http.StatusBadRequest {
				t.Fatalf("err = %v", err)
			}
		}},
		{"unparsable body", http.StatusOK, `{"not":"an array"}`, func(t *testing.T, err error) {
			var ge *gate.Error
			if !errors.As(err, &ge) || ge.Kind != gate.ErrorKindUnknown {
				t.Fatalf("err = %v", err)
			}
		}},
	}
	var i int
	for i = 0; i < len(cases); i++ {
		t.Run(cases[i].name, func(t *testing.T) {
			var srv *httptest.Server = cancelBatchServer(t, cases[i].status, cases[i].body, nil)
			var fut *Client = newFuturesTestClient(t, srv.URL)
			var results []types.CancelBatchResult
			var err error
			results, err = fut.Trading().CancelBatchOrdersWithResults(context.Background(), cancelBatchRequests())
			cases[i].check(t, err)
			var j int
			for j = 0; j < 3; j++ {
				if results[j].Status != gate.BatchRowNoAnswer || results[j].Err != err {
					t.Fatalf("row %d: %+v, want no_answer with the request error", j, results[j])
				}
			}
			if results[3].Status != gate.BatchRowNotSent {
				t.Fatalf("row 3: %+v", results[3])
			}
		})
	}
}

func TestCancelBatchOrdersWithResults_NothingValidSendsNothing(t *testing.T) {
	var srv *httptest.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	var fut *Client = newFuturesTestClient(t, srv.URL)
	var results []types.CancelBatchResult
	var err error
	results, err = fut.Trading().CancelBatchOrdersWithResults(context.Background(), []types.CancelOrderRequest{{Contract: "BTC_USDT"}})
	if err != nil || len(results) != 1 || results[0].Status != gate.BatchRowNotSent {
		t.Fatalf("results = %+v, err = %v", results, err)
	}
}
