package plist

import (
	"bytes"
	"testing"
	"time"
)

func TestRoundTrip(t *testing.T) {
	ts := time.Date(2026, 12, 6, 12, 34, 56, 0, time.UTC)
	in := map[string]any{
		"appleId":       "user@example.com",
		"attempt":       "1",
		"boolTrue":      true,
		"boolFalse":     false,
		"intVal":        int64(-22947),
		"realVal":       3.14,
		"kbsync":        []byte{0x00, 0x04, 0xde, 0xad, 0xbe, 0xef},
		"dateVal":       ts,
		"emptyDict":     map[string]any{},
		"emptyArray":    []any{},
		"nestedArray":   []any{"a", int64(42), map[string]any{"x": "y"}},
		"xmlEscapeTest": "a < b & c > d",
	}

	raw, err := MarshalXML(in)
	if err != nil {
		t.Fatalf("MarshalXML: %v", err)
	}
	got, err := UnmarshalXMLDict(raw)
	if err != nil {
		t.Fatalf("UnmarshalXMLDict: %v\nXML:\n%s", err, raw)
	}

	if got["appleId"] != "user@example.com" {
		t.Fatalf("appleId = %v", got["appleId"])
	}
	if got["boolTrue"] != true || got["boolFalse"] != false {
		t.Fatalf("bools = %v, %v", got["boolTrue"], got["boolFalse"])
	}
	if got["intVal"] != int64(-22947) {
		t.Fatalf("intVal = %T %v", got["intVal"], got["intVal"])
	}
	if got["realVal"] != 3.14 {
		t.Fatalf("realVal = %v", got["realVal"])
	}
	if b, ok := got["kbsync"].([]byte); !ok || !bytes.Equal(b, []byte{0x00, 0x04, 0xde, 0xad, 0xbe, 0xef}) {
		t.Fatalf("kbsync = %T %x", got["kbsync"], got["kbsync"])
	}
	if d, ok := got["dateVal"].(time.Time); !ok || !d.Equal(ts) {
		t.Fatalf("dateVal = %T %v", got["dateVal"], got["dateVal"])
	}
	if got["xmlEscapeTest"] != "a < b & c > d" {
		t.Fatalf("xmlEscapeTest = %q", got["xmlEscapeTest"])
	}
	arr, ok := got["nestedArray"].([]any)
	if !ok || len(arr) != 3 || arr[0] != "a" || arr[1] != int64(42) {
		t.Fatalf("nestedArray = %#v", got["nestedArray"])
	}
	sub, ok := arr[2].(map[string]any)
	if !ok || sub["x"] != "y" {
		t.Fatalf("nestedArray[2] = %#v", arr[2])
	}
}
