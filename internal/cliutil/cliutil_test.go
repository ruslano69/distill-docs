package cliutil

import (
	"bytes"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/ruslano69/distill-docs/internal/knowledge"
)

func TestSplitPositionalFlag(t *testing.T) {
	tests := []struct {
		args     []string
		wantPos  string
		wantRest []string
	}{
		{[]string{"SPEC-42", "--json"}, "SPEC-42", []string{"--json"}},
		{[]string{"--json", "SPEC-42"}, "SPEC-42", []string{"--json"}},
		{[]string{"SPEC-42", "--limit", "5", "--json"}, "SPEC-42", []string{"--limit", "5", "--json"}},
		// Pre-existing limitation (preserved, not introduced here): a flag's
		// bare VALUE ahead of the slug is mistaken for the positional, since
		// this function has no notion of which flags take an argument.
		{[]string{"--limit", "5", "SPEC-42", "--json"}, "5", []string{"--limit", "SPEC-42", "--json"}},
		{[]string{"--json"}, "", []string{"--json"}},
		{[]string{}, "", []string{}},
		{[]string{"SPEC-1", "SPEC-2"}, "SPEC-1", []string{"SPEC-2"}}, // only the first bare token is positional
	}
	for _, tc := range tests {
		pos, rest := SplitPositionalFlag(tc.args)
		if pos != tc.wantPos || !reflect.DeepEqual(rest, tc.wantRest) {
			t.Errorf("SplitPositionalFlag(%v) = (%q, %v), want (%q, %v)", tc.args, pos, rest, tc.wantPos, tc.wantRest)
		}
	}
}

func TestParseEmbedding(t *testing.T) {
	tests := []struct {
		raw     string
		want    []float32
		wantErr bool
	}{
		{"", nil, false},
		{"0.1,0.2,0.3", []float32{0.1, 0.2, 0.3}, false},
		{"[0.1,0.2,0.3]", []float32{0.1, 0.2, 0.3}, false},
		{"[ 0.1, 0.2 ]", []float32{0.1, 0.2}, false},
		{"0.1,,0.2", []float32{0.1, 0.2}, false}, // empty segments skipped
		{"0.1,bogus,0.2", nil, true},
	}
	for _, tc := range tests {
		got, err := ParseEmbedding(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseEmbedding(%q) err = %v, wantErr %v", tc.raw, err, tc.wantErr)
			continue
		}
		if err == nil && !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ParseEmbedding(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestTruncate(t *testing.T) {
	if got := Truncate("short", 40); got != "short" {
		t.Errorf("short string should be unchanged, got %q", got)
	}
	long := "this title is definitely longer than forty bytes for sure"
	got := Truncate(long, 20)
	if len(got) != 20 || got[17:] != "..." {
		t.Errorf("Truncate(_, 20) = %q (len %d), want 20 bytes ending in ...", got, len(got))
	}
}

// TestPrintTerms pins the shared suggestion table: one line per term carrying
// its frequencies and IDF, with the weak-key marker on — and only on — terms
// below the IDF floor.
func TestPrintTerms(t *testing.T) {
	var buf bytes.Buffer
	PrintTerms(&buf, []knowledge.Term{
		{Term: "sortable", Docs: 3, Count: 3, IDF: 0.51}, // below WeakKeyIDF
		{Term: "ascending", Docs: 1, Count: 1, IDF: 1.61},
	})
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("want one line per term, got %q", buf.String())
	}
	if !strings.Contains(lines[0], "sortable") || !strings.Contains(lines[0], "weak key") {
		t.Errorf("weak term line = %q, want the weak-key marker", lines[0])
	}
	if strings.Contains(lines[1], "weak key") {
		t.Errorf("sharp term line = %q, should carry no marker", lines[1])
	}
	for _, want := range []string{"docs=1", "count=1", "idf=1.61"} {
		if !strings.Contains(lines[1], want) {
			t.Errorf("line %q missing %s", lines[1], want)
		}
	}
}

// TestPrintTerms_Empty proves an empty vocabulary prints nothing rather than a
// stray header or blank line, so callers can compose the output freely.
func TestPrintTerms_Empty(t *testing.T) {
	var buf bytes.Buffer
	PrintTerms(&buf, nil)
	if buf.Len() != 0 {
		t.Errorf("empty terms printed %q, want nothing", buf.String())
	}
}

// TestProgressLine covers the shared status line: it redraws in place, closes
// with a newline exactly when the run completes, and is nil under --json so a
// piped stream stays clean.
func TestProgressLine(t *testing.T) {
	if p := ProgressLine(io.Discard, "digesting", "pairs", true); p != nil {
		t.Fatal("--json must disable the status line entirely")
	}

	var buf bytes.Buffer
	p := ProgressLine(&buf, "digesting", "pairs", false)
	if p == nil {
		t.Fatal("human output should get a printer")
	}
	p(1, 3)
	got := buf.String()
	if !strings.HasPrefix(got, "\r") || !strings.Contains(got, "digesting [1/3 pairs]") {
		t.Errorf("mid-run line = %q, want a carriage-returned counter", got)
	}
	if strings.Contains(got, "\n") {
		t.Errorf("mid-run line must not break, or it stops redrawing in place: %q", got)
	}

	buf.Reset()
	p(3, 3)
	if got := buf.String(); !strings.HasSuffix(got, "\n") {
		t.Errorf("final line = %q, want a trailing newline so later output starts clean", got)
	}
}
