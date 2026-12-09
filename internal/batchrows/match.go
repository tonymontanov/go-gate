/*
FILE: internal/batchrows/match.go

DESCRIPTION:
Matching of batch answer rows to the request rows that were sent, by id rather
than by position. Shared by the futures and spot sections.

RULES (Match):
 1. An answer row whose key (any of its non-empty keys, in the order given)
    equals the id of a sent request answers that request — the first request
    with that id that has no row yet.
 2. An answer row with NO key at all answers the request at the same index,
    when the answer has exactly as many rows as were sent, that request has
    no row yet, and every row matched by rule 1 sits at its own index (the
    answer is aligned with the request body).
 3. Every other row (a key that matches no request; no key in an answer that
    is not aligned) answers nothing; Match reports it as unmatched.

A row whose key matches nothing is never assigned by position: a row of an
unexpected id is evidence that the answer is NOT the one the position would
suggest, and a wrong assignment would report the outcome of one order as the
outcome of another.
*/

package batchrows

/*
Match returns, for each sent request j, the index of its answer row (rowOf[j],
−1 when none) and whether the row was assigned by position (byPosition[j]).

Parameters:
  - rowKeys: the keys of every answer row, in answer order; a row may carry
    several keys (e.g. an order id and a client text), empty strings are
    ignored;
  - sentIDs: the id of every sent request, in send order.
*/
func Match(rowKeys [][]string, sentIDs []string) ([]int, []bool) {
	var rowOf []int = make([]int, len(sentIDs))
	var byPosition []bool = make([]bool, len(sentIDs))
	var byID map[string][]int = make(map[string][]int, len(sentIDs))
	var j int
	for j = 0; j < len(sentIDs); j++ {
		rowOf[j] = -1
		if sentIDs[j] != "" {
			byID[sentIDs[j]] = append(byID[sentIDs[j]], j)
		}
	}

	var aligned bool = len(rowKeys) == len(sentIDs)
	var keyless []bool = make([]bool, len(rowKeys))
	var k int
	for k = 0; k < len(rowKeys); k++ {
		var hasKey bool
		var matched bool
		var n int
		for n = 0; n < len(rowKeys[k]) && !matched; n++ {
			var key string = rowKeys[k][n]
			if key == "" {
				continue
			}
			hasKey = true
			var candidates []int = byID[key]
			var c int
			for c = 0; c < len(candidates); c++ {
				if rowOf[candidates[c]] >= 0 {
					continue
				}
				rowOf[candidates[c]] = k
				matched = true
				if candidates[c] != k {
					aligned = false
				}
				break
			}
		}
		if !hasKey {
			keyless[k] = true
		}
	}

	if !aligned {
		return rowOf, byPosition
	}
	for k = 0; k < len(rowKeys); k++ {
		if keyless[k] && rowOf[k] < 0 {
			rowOf[k] = k
			byPosition[k] = true
		}
	}
	return rowOf, byPosition
}
