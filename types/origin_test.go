package types

import (
	"encoding/json"
	"strings"
	"testing"
)

// An origin is a kind and named attributes — never a concatenated string.
func TestOriginAttrAndIs(t *testing.T) {
	o := Origin{Kind: "slack", Attrs: map[string]string{"conversation": "C1", "thread": "1.2"}}
	if o.Attr("conversation") != "C1" || o.Attr("thread") != "1.2" || o.Attr("missing") != "" {
		t.Errorf("Attr = %v", o.Attrs)
	}
	if !o.Is("slack") || o.Is("telegram") {
		t.Error("Is")
	}
	var zero Origin
	if zero.Attr("x") != "" || zero.KindOr("user") != "user" || o.KindOr("user") != "slack" {
		t.Error("the zero origin must read as empty, and KindOr must default only when empty")
	}
}

// With returns a copy: the original is never changed (origins travel between
// goroutines and are stored).
func TestOriginWithIsACopy(t *testing.T) {
	a := Origin{Kind: "task", Attrs: map[string]string{"name": "b"}}
	b := a.With("exit", "3")
	if a.Attr("exit") != "" || b.Attr("exit") != "3" || b.Attr("name") != "b" {
		t.Errorf("a=%v b=%v", a.Attrs, b.Attrs)
	}
	if c := (Origin{Kind: "x"}).With("k", ""); len(c.Attrs) != 0 {
		t.Errorf("an empty value is not an attribute: %v", c.Attrs)
	}
}

// Equal compares kind and attributes as sets, so the order a producer built
// them in does not matter.
func TestOriginEqual(t *testing.T) {
	a := Origin{Kind: "slack", Attrs: map[string]string{"conversation": "C1", "user": "U1"}}
	b := Origin{Kind: "slack", Attrs: map[string]string{"user": "U1", "conversation": "C1"}}
	if !a.Equal(b) || a.Equal(b.With("thread", "1")) || a.Equal(Origin{Kind: "telegram", Attrs: a.Attrs}) {
		t.Error("Equal")
	}
	if !(Origin{}).Equal(Origin{Attrs: map[string]string{}}) {
		t.Error("nil and empty attributes are the same origin")
	}
}

// String is for logs and the TUI only: deterministic, never parsed back.
func TestOriginStringIsDeterministicDisplay(t *testing.T) {
	o := Origin{Kind: "slack", Attrs: map[string]string{"thread": "1.2", "conversation": "C1", "user": "U1"}}
	if got := o.String(); got != "slack conversation=C1 thread=1.2 user=U1" {
		t.Errorf("String = %q", got)
	}
	if got := (Origin{Kind: "user"}).String(); got != "user" {
		t.Errorf("String = %q", got)
	}
}

// The wire form: kind and attributes as two fields, attrs omitted when none.
func TestOriginJSON(t *testing.T) {
	b, _ := json.Marshal(Origin{Kind: "task", Attrs: map[string]string{"name": "b", "exit": "0"}})
	if string(b) != `{"kind":"task","attrs":{"exit":"0","name":"b"}}` {
		t.Errorf("json = %s", b)
	}
	b, _ = json.Marshal(Origin{Kind: "user"})
	if strings.Contains(string(b), "attrs") {
		t.Errorf("attrs must be omitted when none: %s", b)
	}
}

// A stored origin may be the OLD form — a plain string written before origins
// had attributes ("slack:C0123", a schedule saved by an older harness). It is
// read as it was written: the whole string as the kind, nothing parsed out of
// it (history stays history). The new form is the object.
func TestOriginUnmarshalReadsTheOldStringForm(t *testing.T) {
	var o Origin
	if err := json.Unmarshal([]byte(`"slack:C0123"`), &o); err != nil {
		t.Fatal(err)
	}
	if o.Kind != "slack:C0123" || len(o.Attrs) != 0 {
		t.Errorf("old string = %+v", o)
	}
	if err := json.Unmarshal([]byte(`{"kind":"slack","attrs":{"conversation":"C1"}}`), &o); err != nil {
		t.Fatal(err)
	}
	if o.Kind != "slack" || o.Attr("conversation") != "C1" {
		t.Errorf("object = %+v", o)
	}
	if err := json.Unmarshal([]byte(`""`), &o); err != nil || !o.IsZero() {
		t.Errorf("empty string = %+v, %v", o, err)
	}
	if err := json.Unmarshal([]byte(`null`), &o); err != nil || !o.IsZero() {
		t.Errorf("null = %+v, %v", o, err)
	}
}

// One rule for an attribute name, shared by the envelope, the session and the
// API frontiers: a plain lower-case identifier of 1-32 characters, never "type".
func TestValidOriginKey(t *testing.T) {
	for k, want := range map[string]bool{
		"id": true, "ticket": true, "conversation": true, "ok_1": true, "a": true, "_": true,
		strings.Repeat("a", 32): true, strings.Repeat("a", 33): false,
		"": false, "type": false, "Type": false, "Bad-Key": false, "sp ace": false, `q"uote`: false,
		"Ticket": false, "a>b": false, "ñ": false, "a\n": false,
	} {
		if got := ValidOriginKey(k); got != want {
			t.Errorf("ValidOriginKey(%q) = %v, want %v", k, got, want)
		}
	}
}

// CheckOriginAttrs names the first invalid key (sorted, so the message is
// stable) and accepts nil and valid maps.
func TestCheckOriginAttrs(t *testing.T) {
	if err := CheckOriginAttrs(nil); err != nil {
		t.Errorf("nil: %v", err)
	}
	if err := CheckOriginAttrs(map[string]string{"id": "x", "ticket": "42"}); err != nil {
		t.Errorf("valid: %v", err)
	}
	err := CheckOriginAttrs(map[string]string{"zed-x": "1", "Bad-Key": "x", "id": "ok"})
	if err == nil || !strings.Contains(err.Error(), `"Bad-Key"`) || !strings.Contains(err.Error(), "a-z, 0-9, _") {
		t.Errorf("err = %v, want it to name \"Bad-Key\" and the rule", err)
	}
	if err := CheckOriginAttrs(map[string]string{"type": "user"}); err == nil {
		t.Error("type was accepted")
	}
}
