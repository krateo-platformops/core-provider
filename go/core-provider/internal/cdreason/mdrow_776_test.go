package cdreason

import (
	"os"
	"strings"
	"testing"
)

// cells splits a markdown table row on UNESCAPED pipes, the way GitHub and a column-counting parser do.
func cells(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	var out []string
	var cur strings.Builder
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '\\' && i+1 < len(line) && line[i+1] == '|':
			cur.WriteString(`\|`)
			i++
		case line[i] == '|':
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteByte(line[i])
		}
	}
	return append(out, strings.TrimSpace(cur.String()))
}

// #776: a `|` in a meaning ("number|string") is escaped in every cell, so the row keeps the header's
// cell count. The control is the same row with the pipe unescaped, which has one cell too many: it
// proves the counter can tell.
func TestMdRowEscapesAPipeInAnyCell(t *testing.T) {
	row := mdRow("Ready", "`Fixture`", "True", "a|b", "number|string field")
	if want := "| Ready | `Fixture` | True | a\\|b | number\\|string field |\n"; row != want {
		t.Fatalf("row = %q, want %q", row, want)
	}
	if n := len(cells(row)); n != 5 {
		t.Fatalf("an escaped row has %d cells, want 5: %q", n, row)
	}
	if n := len(cells("| Ready | `Fixture` | True | a|b | number|string field |")); n != 7 {
		t.Fatalf("control: the unescaped row has %d cells, want 7 (the counter cannot tell)", n)
	}
}

// Every row of the committed table has the header's cell count. This is the check installer's
// parser and GitHub apply, applied to the file this package generates.
func TestCommittedTableRowsHaveTheHeadersCellCount(t *testing.T) {
	raw, err := os.ReadFile(cdReadyReasonsDoc)
	if err != nil {
		t.Fatal(err)
	}
	header, rows := 0, 0
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "| ") && !strings.HasPrefix(line, "|---") {
			continue
		}
		n := len(cells(line))
		if header == 0 {
			header = n
			continue
		}
		rows++
		if n != header {
			t.Errorf("%s has %d cells, the header %d: %s", cdReadyReasonsDoc, n, header, line)
		}
	}
	if header < 5 || rows < 10 {
		t.Fatalf("parsed a header of %d cells and %d rows from %s: the check read nothing", header, rows, cdReadyReasonsDoc)
	}
}
