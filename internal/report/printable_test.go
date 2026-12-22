package report

import (
	"bytes"
	"strings"
	"testing"
)

func TestPrintable(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"tabs\tand\nbreaks\r\nstay", "tabs\tand\nbreaks\nstay"},
		{"\x1b[1;31mFAIL\x1b[0m ü 日本 👩‍💻", "FAIL ü 日本 👩‍💻"},
		{"up\x1b[2A\x1b[2Kgone", `up\x1b[2A\x1b[2Kgone`},
		{"50%\r100%\b\a\x7f", `50%\r100%\x08\x07\x7f`},
		{"\x1b]0;title\x07", `\x1b]0;title\x07`},
		{"c1 \u009b2J \x9b2J", `c1 \x9b2J ` + "\uFFFD2J"},
		{"\u202egnp.exe\u2066 \u2028 \u200b", `\u202egnp.exe\u2066 \u2028 \u200b`},
		{"\U000e0041", `\U000e0041`},
	} {
		if got := Printable(c.in); got != c.want {
			t.Errorf("Printable(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got := OneLine("a\n\tb  c\r\n"); got != "a  b  c" {
		t.Errorf("OneLine = %q", got)
	}
}

// Whatever a report holds, the terminal gets the printer's own styles and
// no other control character.
func TestTerminalTextIsPrintable(t *testing.T) {
	const bad = "x\x1b[2J\x1b[1A\r\x1b]0;t\x07\u202e\x1b[32mOutcome: ready.\x1b[0m"
	r := &Report{Command: "sync", Outcome: VerificationFailed, Reason: bad,
		Results: []Result{{Carry: CarryRef{SHA: strings.Repeat("1", 40), Subject: bad}, Outcome: Clean, ReplayedSHA: strings.Repeat("2", 40),
			Checks: []Check{{Name: bad, Result: Fail, Path: bad, Evidence: bad, Lines: []string{bad, "a\ttabbed"}}}}},
		FinalChecks: []Check{{Name: "verify", Result: Fail, Evidence: bad, Command: bad, Lines: []string{bad}}},
		Summary:     []string{bad}, NextActions: []Action{{Command: bad, Description: bad}}}
	for _, color := range []bool{false, true} {
		var b bytes.Buffer
		WriteTextWith(&b, r, TextOptions{Color: color, DestRef: bad, Cwd: "/" + bad})
		out := b.String()
		if !strings.Contains(out, `x\x1b[2J\x1b[1A\r`) || !strings.Contains(out, "a\ttabbed") {
			t.Fatalf("color %v: the text is missing:\n%q", color, out)
		}
		if got := strings.Contains(out, "\x1b["); got != color {
			t.Errorf("color %v: styles %v", color, got)
		}
		if left := colours.ReplaceAllString(out, ""); left != Printable(left) {
			t.Errorf("color %v: control characters in:\n%q", color, left)
		}
		if strings.Contains(out, "\x1b[32mOutcome") {
			t.Errorf("color %v: the text brought its own colour:\n%q", color, out)
		}
	}
}
