/*
FILE: internal/codec/flex-string.go

DESCRIPTION:
FlexString is a string that decodes from EITHER a JSON string or a bare JSON
scalar token (number/bool). Gate types identifiers inconsistently across
transports and channels: the futures.usertrades push documents "id" and
"order_id" as strings ("3335259", "4883"), while the same ids are bare integers
elsewhere (futures.orders "id": 4872460, REST FuturesOrder.id). A payload field
that must survive both forms keeps the token text verbatim — no int64
round-trip, so an id wider than int64 is never corrupted.

Like FlexDecimal it is tolerant: null, empty or malformed input decodes to ""
rather than failing the surrounding hot-path decode of a push.
*/

package codec

// FlexString wraps string to accept the string-or-number wire forms Gate uses
// interchangeably for identifiers.
type FlexString string

// UnmarshalJSON implements json.Unmarshaler for both the quoted string and the
// bare scalar representations. Empty/null/malformed input decodes to "".
func (f *FlexString) UnmarshalJSON(b []byte) error {
	*f = ""
	if len(b) == 0 {
		return nil
	}
	if b[0] == '"' {
		// String form: go through the regular parser so escapes are honoured.
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			// Tolerant: leave "", do not fail the surrounding decode.
			return nil
		}
		*f = FlexString(s)
		return nil
	}
	var s string = string(b)
	if s == "null" {
		return nil
	}
	*f = FlexString(s)
	return nil
}
