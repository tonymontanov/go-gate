/*
FILE: internal/batchrows/match_test.go

DESCRIPTION:
Unit tests of Match: rows matched by id regardless of order, repeated ids,
keyless rows by position only in an aligned answer, rows of an unknown id
never assigned, a short answer.
*/

package batchrows

import (
	"reflect"
	"testing"
)

func TestMatch(t *testing.T) {
	var cases = []struct {
		name       string
		rowKeys    [][]string
		sent       []string
		rowOf      []int
		byPosition []bool
	}{
		{
			name:       "by id in another order",
			rowKeys:    [][]string{{"2"}, {"1"}},
			sent:       []string{"1", "2"},
			rowOf:      []int{1, 0},
			byPosition: []bool{false, false},
		},
		{
			name:       "second key (client text) matches",
			rowKeys:    [][]string{{"101", "t-a"}, {"", "t-b"}},
			sent:       []string{"t-a", "t-b"},
			rowOf:      []int{0, 1},
			byPosition: []bool{false, false},
		},
		{
			name:       "repeated id takes the next free request",
			rowKeys:    [][]string{{"7"}, {"7"}},
			sent:       []string{"7", "7"},
			rowOf:      []int{0, 1},
			byPosition: []bool{false, false},
		},
		{
			name:       "short answer leaves the request without a row",
			rowKeys:    [][]string{{"2"}},
			sent:       []string{"1", "2", "3"},
			rowOf:      []int{-1, 0, -1},
			byPosition: []bool{false, false, false},
		},
		{
			name:       "keyless row by position in an aligned answer",
			rowKeys:    [][]string{{"1"}, {}, {"3"}},
			sent:       []string{"1", "t-x", "3"},
			rowOf:      []int{0, 1, 2},
			byPosition: []bool{false, true, false},
		},
		{
			name:       "keyless row not assigned when an id-matched row is out of place",
			rowKeys:    [][]string{{"3"}, {}, {"1"}},
			sent:       []string{"1", "t-x", "3"},
			rowOf:      []int{2, -1, 0},
			byPosition: []bool{false, false, false},
		},
		{
			name:       "keyless row not assigned in a short answer",
			rowKeys:    [][]string{{}},
			sent:       []string{"1", "2"},
			rowOf:      []int{-1, -1},
			byPosition: []bool{false, false},
		},
		{
			name:       "row of an unknown id is never assigned by position",
			rowKeys:    [][]string{{"999"}, {"2"}},
			sent:       []string{"t-a", "2"},
			rowOf:      []int{-1, 1},
			byPosition: []bool{false, false},
		},
	}
	var i int
	for i = 0; i < len(cases); i++ {
		var rowOf []int
		var byPosition []bool
		rowOf, byPosition = Match(cases[i].rowKeys, cases[i].sent)
		if !reflect.DeepEqual(rowOf, cases[i].rowOf) || !reflect.DeepEqual(byPosition, cases[i].byPosition) {
			t.Errorf("%s: rowOf=%v byPosition=%v, want %v %v", cases[i].name, rowOf, byPosition, cases[i].rowOf, cases[i].byPosition)
		}
	}
}
