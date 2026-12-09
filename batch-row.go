/*
FILE: batch-row.go

DESCRIPTION:
Per-row outcome of a batch call (BatchRowStatus), shared by the sections that
report the result of every request row separately
(futures / spot TradingClient.CancelBatchOrdersWithResults).

Why a separate status: the aggregated error of a batch call (errors.Join of the
rejected rows) cannot tell "the venue refused to cancel this row" from "the
venue answer has no row for this request" and from "the request never reached
the venue". A caller that keeps state per order (an id map, an open-orders
ledger) needs the three apart: only an answered row is a fact about the order.
*/

package gate

// BatchRowStatus — what is known about one request row of a batch call.
type BatchRowStatus string

const (
	// BatchRowSucceeded — the venue answered the row with success.
	BatchRowSucceeded BatchRowStatus = "succeeded"
	// BatchRowRejected — the venue answered the row with succeeded=false; the
	// result carries the row's Label and Message.
	BatchRowRejected BatchRowStatus = "rejected"
	// BatchRowNoAnswer — the row was sent, but no answer row is matched to it:
	// the request failed (transport, timeout, non-2xx, unparsable body — the
	// request error is in the result's Err) or the answer has no row for it
	// (Err is nil). What the venue did with the row is not known. A non-2xx
	// answer with a Gate label (Err is *Error with HTTPStatus set) is the
	// venue's answer to the request as a whole; whether a batch the venue has
	// partly processed can still end with such an answer is not documented.
	BatchRowNoAnswer BatchRowStatus = "no_answer"
	// BatchRowNotSent — the row was dropped before sending because the request
	// is invalid; Err says why. The other rows of the batch were sent.
	BatchRowNotSent BatchRowStatus = "not_sent"
)
