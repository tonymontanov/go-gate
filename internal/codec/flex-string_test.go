package codec

import "testing"

func TestFlexString_StringAndNumberForms(t *testing.T) {
	var v struct {
		ID      FlexString `json:"id"`
		OrderID FlexString `json:"order_id"`
		Missing FlexString `json:"missing"`
		Null    FlexString `json:"null_field"`
	}
	var err error = Unmarshal([]byte(`{"id":"3335259","order_id":4883,"null_field":null}`), &v)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if v.ID != "3335259" {
		t.Fatalf("string form: %q", v.ID)
	}
	if v.OrderID != "4883" {
		t.Fatalf("number form: %q", v.OrderID)
	}
	if v.Missing != "" || v.Null != "" {
		t.Fatalf("missing/null must decode to empty: %q / %q", v.Missing, v.Null)
	}
}

func TestFlexString_EscapesAndTolerance(t *testing.T) {
	var v struct {
		Text FlexString `json:"text"`
	}
	if err := Unmarshal([]byte(`{"text":"t-a\"b"}`), &v); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if v.Text != `t-a"b` {
		t.Fatalf("escape not honoured: %q", v.Text)
	}
	// A bare non-string scalar (bool) is kept verbatim rather than failing.
	if err := Unmarshal([]byte(`{"text":true}`), &v); err != nil {
		t.Fatalf("Unmarshal bool: %v", err)
	}
	if v.Text != "true" {
		t.Fatalf("bool token: %q", v.Text)
	}
}
