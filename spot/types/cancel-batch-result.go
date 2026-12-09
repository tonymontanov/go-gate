/*
FILE: spot/types/cancel-batch-result.go

DESCRIPTION:
CancelBatchResult — the outcome of one request row of
TradingClient.CancelBatchOrdersWithResults, in the order of the input requests.
Answer rows are matched to the requests by id or client text, not by position
(see the method's comment for the rules).
*/

package types

import gate "github.com/tonymontanov/go-gate/v2"

// CancelBatchResult — what is known about one cancel request of a batch.
type CancelBatchResult struct {
	// ID — the id sent for this row: the numeric order id, or the client text
	// with the "t-" prefix. Empty for a row that was not sent.
	ID string
	// Status — succeeded / rejected / no_answer / not_sent (gate.BatchRowStatus).
	Status gate.BatchRowStatus
	// AnswerID — the "id" of the venue answer row matched to this request.
	// Empty without an answer row.
	AnswerID string
	// ByPosition — the answer row carried neither an id nor a text and was
	// matched by its position in an answer aligned with the request body.
	ByPosition bool
	// Label / Message — the venue's reason for a rejected row.
	Label   string
	Message string
	// Err — rejected: *gate.Error built from the row (HTTPStatus 0);
	// no_answer: the error of the request, nil when the answer simply had no
	// row for this request; not_sent: why the row was dropped; succeeded: nil.
	Err error
}
