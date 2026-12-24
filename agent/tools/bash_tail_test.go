package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func writeLog(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "x.log")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// LogTail gives the last lines of a log: the model needs the end of a failure,
// not the whole output.
func TestLogTailKeepsTheLastLinesAndSaysWhenItCutEarlierOnes(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 30; i++ {
		b.WriteString("line " + strings.Repeat("x", 0) + string(rune('A'+i%26)) + "\n")
	}
	got, more := LogTail(writeLog(t, b.String()), 10, 4000)
	lines := strings.Split(got, "\n")
	if len(lines) != 10 || !more {
		t.Fatalf("%d lines, more=%v, want 10 and more", len(lines), more)
	}
	if lines[9] != "line "+string(rune('A'+30%26)) {
		t.Errorf("the last line is %q", lines[9])
	}
	short, more := LogTail(writeLog(t, "only\ntwo\n"), 10, 4000)
	if short != "only\ntwo" || more {
		t.Errorf("a short log is returned whole: %q more=%v", short, more)
	}
	if got, more := LogTail(writeLog(t, ""), 10, 4000); got != "" || more {
		t.Errorf("empty log: %q %v", got, more)
	}
	if got, _ := LogTail(filepath.Join(t.TempDir(), "missing.log"), 10, 4000); got != "" {
		t.Errorf("a missing log must give nothing, not an error: %q", got)
	}
}

// The byte cap holds however the output looks, and never cuts a character in
// two nor starts on half a line.
func TestLogTailRespectsTheByteCap(t *testing.T) {
	long := strings.Repeat("ñ", 5000) + "\nTHE END\n"
	got, more := LogTail(writeLog(t, long), 10, 100)
	if len(got) > 100 || !more {
		t.Errorf("%d bytes, more=%v: over the cap", len(got), more)
	}
	if !strings.HasSuffix(got, "THE END") {
		t.Errorf("the tail must end at the end of the log: %q", got)
	}
	for _, r := range got {
		if r == '\uFFFD' {
			t.Errorf("the cut split a character: %q", got)
		}
	}
	// one line longer than the cap on its own: still capped, still the END of it
	one, _ := LogTail(writeLog(t, strings.Repeat("a", 900)+"TAIL"), 10, 50)
	if len(one) > 50 || !strings.HasSuffix(one, "TAIL") {
		t.Errorf("one huge line: %d bytes %q", len(one), one)
	}
}

// What a process prints goes into a prompt, so control characters and terminal
// escapes are removed: they mean nothing to the model and must not travel.
func TestLogTailRemovesEscapesAndControlCharacters(t *testing.T) {
	raw := "\x1b[31mred\x1b[0m text\x1b]0;title\x07 more\r\nprogress 50%\rprogress 100%\n\x00bad\x07byte\nok\xff\xfe end\n"
	got, _ := LogTail(writeLog(t, raw), 10, 4000)
	for _, bad := range []string{"\x1b", "\x07", "\x00", "[31m", "title"} {
		if strings.Contains(got, bad) {
			t.Errorf("%q still in the tail: %q", bad, got)
		}
	}
	for _, want := range []string{"red text", "more", "progress 100%", "badbyte", "end"} {
		if !strings.Contains(got, want) {
			t.Errorf("the tail lost %q: %q", want, got)
		}
	}
}

// The cut lands INSIDE a multi-byte character on purpose (an odd cap over a log of
// 2-byte characters): the tail must still be valid text, never half a character.
func TestLogTailNeverStartsInsideACharacter(t *testing.T) {
	log := strings.Repeat("ñ", 400) + "\n"
	for _, cap := range []int{99, 101, 51, 7} {
		got, more := LogTail(writeLog(t, log), 10, cap)
		if !more || len(got) > cap {
			t.Errorf("cap %d: %d bytes, more=%v", cap, len(got), more)
		}
		if !utf8.ValidString(got) {
			t.Errorf("cap %d: the tail is not valid UTF-8: %q", cap, got)
		}
		if strings.ContainsRune(got, utf8.RuneError) {
			t.Errorf("cap %d: a broken character in %q", cap, got)
		}
	}
}

// Invalid UTF-8 a process printed (binary output) is dropped, not passed on and
// not turned into replacement characters.
func TestLogTailDropsInvalidUTF8(t *testing.T) {
	got, _ := LogTail(writeLog(t, "ok\xff\xfe\xc3 fine\n"), 10, 4000)
	if got != "ok fine" {
		t.Errorf("got %q, want \"ok fine\"", got)
	}
	if !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
		t.Errorf("not clean: %q", got)
	}
}

// A progress bar rewrites its line with \r: only its last state is kept, and a
// \r\n line ending is just a line ending.
func TestLogTailResolvesCarriageReturns(t *testing.T) {
	got, _ := LogTail(writeLog(t, "download 10%\rdownload 55%\rdownload 100%\nnext\r\nlast\n"), 10, 4000)
	if got != "download 100%\nnext\nlast" {
		t.Errorf("got %q", got)
	}
}
