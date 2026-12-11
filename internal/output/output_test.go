package output

import (
	"bytes"
	"strings"
	"testing"
)

type item struct {
	ID        string `json:"id"`
	CreatedAt string `json:"created_at"`
	Note      string `json:"note,omitempty"`
}

func TestValid(t *testing.T) {
	for _, f := range Formats {
		if !Valid(f) {
			t.Errorf("Valid(%q) = false", f)
		}
	}
	for _, f := range []string{"", "xml", "JSON", "wide"} {
		if Valid(f) {
			t.Errorf("Valid(%q) = true", f)
		}
	}
}

func TestPrintTable(t *testing.T) {
	var b bytes.Buffer
	tab := Table{Header: []string{"ID", "NAME"}, Rows: [][]string{{"1", "web"}, {"22", "database"}}}
	if err := Print(&b, "table", []item{{ID: "ignored"}}, tab); err != nil {
		t.Fatal(err)
	}
	want := "ID   NAME\n1    web\n22   database\n"
	if b.String() != want {
		t.Errorf("table = %q, want %q", b.String(), want)
	}
	b.Reset()
	if err := Print(&b, "table", nil, Table{Header: []string{"ID"}}); err != nil || b.String() != "ID\n" {
		t.Errorf("empty table = %q, %v", b.String(), err)
	}
}

func TestPrintJSONUsesTheData(t *testing.T) {
	var b bytes.Buffer
	if err := Print(&b, "json", []item{{ID: "a", CreatedAt: "now"}}, Table{Header: []string{"X"}}); err != nil {
		t.Fatal(err)
	}
	want := "[\n  {\n    \"id\": \"a\",\n    \"created_at\": \"now\"\n  }\n]\n"
	if b.String() != want {
		t.Errorf("json = %q, want %q", b.String(), want)
	}
}

func TestPrintYAMLKeepsAPIFieldNames(t *testing.T) {
	var b bytes.Buffer
	if err := Print(&b, "yaml", item{ID: "a", CreatedAt: "now", Note: "hi"}, Table{}); err != nil {
		t.Fatal(err)
	}
	want := "created_at: now\nid: a\nnote: hi\n"
	if b.String() != want {
		t.Errorf("yaml = %q, want %q", b.String(), want)
	}
	b.Reset()
	if err := Print(&b, "yaml", []item{{ID: "a"}, {ID: "b"}}, Table{}); err != nil || !strings.HasPrefix(b.String(), "- created_at: \"\"\n  id: a\n") {
		t.Errorf("yaml list = %q, %v", b.String(), err)
	}
}

func TestPrintReportsEncodeErrors(t *testing.T) {
	bad := map[string]any{"ch": make(chan int)}
	for _, f := range []string{"json", "yaml"} {
		if err := Print(&bytes.Buffer{}, f, bad, Table{}); err == nil {
			t.Errorf("%s: unencodable data printed without error", f)
		}
	}
}

func TestFields(t *testing.T) {
	var b bytes.Buffer
	if err := Fields(&b, [][2]string{{"ID", "1"}, {"Status message", "ok"}}); err != nil {
		t.Fatal(err)
	}
	want := "ID:              1\nStatus message:  ok\n"
	if b.String() != want {
		t.Errorf("fields = %q, want %q", b.String(), want)
	}
}
