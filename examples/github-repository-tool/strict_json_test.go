package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

type strictFixture struct {
	Content string `json:"content_text"`
	Files   []struct {
		Path     string          `json:"path"`
		Expected json.RawMessage `json:"expected_blob_sha"`
	} `json:"files"`
}

func TestStrictJSONPreservesTextAndBlobPresence(t *testing.T) {
	wire := `{"content_text":"\ufeffEspañol\r\ne\u0301 ≠ é \ud83d\udcd8 \ufffd","files":[{"path":"nuevo.md","expected_blob_sha":null},{"path":"other.md"}]}`
	var got strictFixture
	if err := decodeStrict(strings.NewReader(wire), len(wire), &got); err != nil {
		t.Fatal(err)
	}
	want := "\ufeffEspañol\r\ne\u0301 ≠ é 📘 \ufffd"
	if got.Content != want || !bytes.Equal(got.Files[0].Expected, []byte("null")) || got.Files[1].Expected != nil {
		t.Fatalf("payload or null-vs-omitted field changed: %#v", got)
	}
	for _, content := range []string{"", "\ufeff# Español\r\n", `literal \uD800`, "é e\u0301 📘 \ufffd"} {
		encoded, err := json.Marshal(struct {
			Content string `json:"content_text"`
		}{content})
		if err != nil {
			t.Fatal(err)
		}
		var decoded strictFixture
		if err := decodeStrict(bytes.NewReader(encoded), len(encoded), &decoded); err != nil || decoded.Content != content {
			t.Errorf("exact round trip failed: error=%v got=%q want=%q", err, decoded.Content, content)
		}
	}
}

func TestStrictJSONRejectsAmbiguousAndMalformedPayloads(t *testing.T) {
	for _, wire := range []string{
		`{"content_text":"one","content_text":"two"}`,
		`{"content_text":"one","content\u005ftext":"two"}`,
		`{"content_text":"one","Content_Text":"two"}`,
		`{"content_text":"one","extra":true}`,
		`{"files":[{"path":"x","path":"y"}]}`,
		`{"files":[{"unknown":1}]}`,
		`{"content_text":"\ud800"}`,
		`{"content_text":"\udfff"}`,
		`{"content_text":"\ud800\u0041"}`,
		`{"content_text":"\ud800\ud800"}`,
		`{"content_text":"\ud800x\udc00"}`,
		`{"content_text":"\u123"}`,
		`{"content_text":"\uXXXX"}`,
		"{\"content_text\":\"\xff\"}",
		`{"content_text":null}`, `{"files":null}`, `null`,
		`{"content_text":7}`, `{"files":[null]}`,
		`{} {}`, `{} true`, `{}`, // Last case is bounded below rather than malformed.
	} {
		limit := len(wire)
		if wire == "{}" {
			limit--
		}
		var got strictFixture
		if err := decodeStrict(strings.NewReader(wire), limit, &got); err == nil {
			t.Errorf("accepted invalid payload %q", wire)
		}
	}
}

func TestStrictJSONFailureDoesNotPartiallyModifyDestination(t *testing.T) {
	want := strictFixture{Content: "original"}
	got := want
	if err := decodeStrict(strings.NewReader(`{"content_text":"changed","files":1}`), 1024, &got); err == nil {
		t.Fatal("accepted wrong nested type")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("failed decode partially modified the destination")
	}
	for _, dst := range []any{nil, (*strictFixture)(nil), strictFixture{}} {
		if err := decodeStrict(strings.NewReader(`{}`), 1024, dst); err == nil {
			t.Fatal("invalid destination accepted")
		}
	}
	if err := decodeStrict(nil, 1024, &got); err == nil {
		t.Fatal("nil reader accepted")
	}
	if err := decodeStrict(strings.NewReader(`{}`), 0, &got); err == nil {
		t.Fatal("zero byte limit accepted")
	}
	readerErr := errors.New("fixture read failure")
	if err := decodeStrict(failingJSONReader{readerErr}, 1024, &got); !errors.Is(err, readerErr) {
		t.Fatalf("reader cause lost: %v", err)
	}
}

type failingJSONReader struct{ err error }

func (r failingJSONReader) Read([]byte) (int, error) { return 0, r.err }

var _ io.Reader = failingJSONReader{}

func TestStrictJSONNestingBoundAndMapDuplicates(t *testing.T) {
	var arbitrary map[string]any
	wire := `{"nested":` + strings.Repeat("[", maxJSONNestingDepth+1) + `0` + strings.Repeat("]", maxJSONNestingDepth+1) + `}`
	if err := decodeStrict(strings.NewReader(wire), len(wire), &arbitrary); err == nil {
		t.Fatal("excessive nesting accepted")
	}
	if err := decodeStrict(strings.NewReader(`{"nested":{"a":1,"a":2}}`), 1024, &arbitrary); err == nil {
		t.Fatal("duplicate map key accepted")
	}
	if err := decodeStrict(strings.NewReader(`{"nested":{"a":1},"list":[true,null,"📘"]}`), 1024, &arbitrary); err != nil {
		t.Fatalf("valid arbitrary map rejected: %v", err)
	}
}
