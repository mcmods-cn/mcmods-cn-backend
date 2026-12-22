package main

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

func TestInventoryCursorIsScopedAndBounded(t *testing.T) {
	key := []byte("private-inventory-unit-key-for-test")
	input := pageCursor{time.Unix(1000, 0).UTC(), time.Unix(999, 0).UTC(), "job123456"}
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	o := options{schema: "public", actor: "user12345"}
	o.cursor = body + "." + o.signCursor(key, body)
	if got, err := o.page(key); err != nil || got != input {
		t.Fatal(got, err)
	}
	invalid := []options{o, o, o, o}
	invalid[0].schema = "other"
	invalid[1].actor = "user12346"
	invalid[2].job = input.Job
	invalid[3].cursor += "x"
	for i, bad := range invalid {
		if _, err := bad.page(key); err == nil {
			t.Fatalf("invalid cursor %d accepted", i)
		}
	}
}
