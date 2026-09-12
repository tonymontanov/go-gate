/*
FILE: futures/types/stream-types.go

DESCRIPTION:
Types delivered by the futures WebSocket StreamClient that are not already
covered by the REST domain types (OrderInfo, PositionInfo, Ticker).
*/

package types

import "github.com/shopspring/decimal"

// BookTicker — a best-bid/offer (BBO) update from the futures.book_ticker channel.
// Sizes are in contracts.
type BookTicker struct {
	// Contract — Gate contract, e.g. "BTC_USDT".
	Contract string
	// BidPrice / BidSize — best bid price and size.
	BidPrice decimal.Decimal
	BidSize  decimal.Decimal
	// AskPrice / AskSize — best ask price and size.
	AskPrice decimal.Decimal
	AskSize  decimal.Decimal
	// UpdateID — Gate order-book update id at this BBO ("u").
	UpdateID int64
	// Ts — update time in epoch milliseconds.
	Ts int64
}

// PublicTrade — a public trade from the futures.trades channel.
type PublicTrade struct {
	// ID — Gate trade id.
	ID int64
	// Contract — Gate contract.
	Contract string
	// Price — trade price.
	Price decimal.Decimal
	// Size — absolute trade size in contracts.
	Size decimal.Decimal
	// Side — taker side, derived from the sign of the wire size
	// (Gate: positive = taker buy, negative = taker sell).
	Side SideType
	// Ts — trade time in epoch milliseconds.
	Ts int64
}

// UserTrade — a private fill from the futures.usertrades channel (one element
// of the push array). Sizes are in contracts, as in OrderInfo.
//
// CALIBRATION: field set and types follow Gate's documented futures.usertrades
// push (id, create_time(_ms), contract, order_id, size, price, role, text, fee,
// point_fee); the wire decoder tolerates number-or-string forms for the ids and
// decimals. Not yet verified live (2026-09-12).
type UserTrade struct {
	// ID — Gate trade id (numeric on the wire; 0 if absent or non-numeric).
	ID int64
	// OrderID — the order this fill belongs to (Gate numeric order id as a string).
	OrderID string
	// Contract — Gate contract, e.g. "BTC_USDT".
	Contract string
	// Side — fill side, derived from the sign of the wire size
	// (Gate: positive = buy, negative = sell).
	Side SideType
	// Role — "maker" or "taker".
	Role string
	// Price — fill price.
	Price decimal.Decimal
	// Size — absolute fill size in contracts.
	Size decimal.Decimal
	// Fee — fee charged for this fill in the settle currency, as Gate reports it
	// (a maker rebate arrives negative).
	Fee decimal.Decimal
	// PointFee — fee paid in points, if any.
	PointFee decimal.Decimal
	// Text — client order id ("text") of the order echoed by Gate. Gate's reserved
	// values (web, api, "-", ...) appear here for orders placed without a custom text.
	Text string
	// Ts — fill time in epoch milliseconds.
	Ts int64
}
