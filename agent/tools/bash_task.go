package tools

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
)

// TaskExit is how a background process ended.
type TaskExit struct {
	// Code is the exit code when it ended by itself.
	Code int
	// Signaled is true when it was killed by a signal (a `kill <pid>`, the
	// system running out of memory, Kill); Signal names it ("terminated",
	// "killed", "interrupt"). The code is meaningless then.
	Signaled bool
	Signal   string
	// Err is set when waiting failed for a reason other than the process's own
	// exit status (it could not be waited for at all).
	Err error
}

// Failed reports whether the process did not end successfully.
func (e TaskExit) Failed() bool { return e.Signaled || e.Code != 0 || e.Err != nil }

// String is the short form used in notices: "exit 0", "exit 3", "killed by
// signal terminated".
func (e TaskExit) String() string {
	switch {
	case e.Err != nil:
		return "wait failed: " + e.Err.Error()
	case e.Signaled:
		return "killed by signal " + e.Signal
	}
	return fmt.Sprintf("exit %d", e.Code)
}

// BackgroundProc is a command running detached, supervised by this process.
type BackgroundProc struct {
	// PID is the process id; it also leads the process's own session, so a
	// signal to -PID reaches everything it started that stayed in it.
	PID int
	// LogPath is the temp file that receives its stdout and stderr.
	LogPath string

	cmd  *exec.Cmd
	mu   sync.Mutex
	done bool
}

// StartBackground runs command detached (a session of its own, stdout and
// stderr to a temp log, no stdin, cwd as its working directory) and returns at
// once. A supervisor goroutine waits for it — it is this process's child, so it
// is also reaped — and calls onExit exactly once, on that goroutine, with how it
// ended. If it died by a SIGNAL, whatever is left in its session is killed too:
// `kill <pid>` on a task takes the whole tree it started, not just the shell. If
// it ended by itself nothing else is touched: a server it left running is the
// command's own business. No timeout applies.
func StartBackground(cwd, command string, onExit func(TaskExit)) (*BackgroundProc, error) {
	logFile, err := os.CreateTemp("", "harness-bg-*.log")
	if err != nil {
		return nil, fmt.Errorf("creating the log file: %w", err)
	}
	logPath := logFile.Name()
	cmd := exec.Command("bash", "-c", command)
	cmd.Dir = cwd
	if err := setDetached(cmd); err != nil { // a new session: it escapes the caller's group
		logFile.Close()
		os.Remove(logPath)
		return nil, err
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Stdin = nil
	if err := cmd.Start(); err != nil {
		logFile.Close()
		os.Remove(logPath)
		return nil, fmt.Errorf("starting the command: %w", err)
	}
	logFile.Close() // the child holds its own descriptor
	p := &BackgroundProc{PID: cmd.Process.Pid, LogPath: logPath, cmd: cmd}
	go func() {
		waitErr := cmd.Wait()
		exit := exitOf(cmd, waitErr)
		p.mu.Lock()
		p.done = true
		p.mu.Unlock()
		if exit.Signaled {
			killProcessGroup(cmd)
		}
		if onExit != nil {
			onExit(exit)
		}
	}()
	return p, nil
}

// Kill stops the whole tree the task started and is safe to call any number of
// times, and after the process has already ended (then it does nothing). The
// supervisor reports the end once, as a signal.
func (p *BackgroundProc) Kill() error {
	p.mu.Lock()
	done := p.done
	p.mu.Unlock()
	if done {
		return nil
	}
	killProcessGroup(p.cmd)
	return nil
}

// LogTail is the end of a task's log, ready to put in a prompt: at most lines
// lines and maxBytes bytes, never starting inside a character, with what the
// terminal would have interpreted (escape sequences, control characters,
// invalid UTF-8) removed — those mean nothing to a model, and a process can print
// anything. A line rewritten with a carriage return (a progress bar) keeps its
// last state. more reports that something earlier was left out. A log that
// cannot be read gives "" and false: a notice does not fail for it.
func LogTail(path string, lines, maxBytes int) (tail string, more bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", false
	}
	// Read only the end: a log can be gigabytes. Four times the cap leaves room
	// for the escape sequences and control bytes that cleaning removes.
	window := int64(maxBytes) * 4
	if window < 4096 {
		window = 4096
	}
	start := int64(0)
	if st.Size() > window {
		start = st.Size() - window
		more = true
	}
	buf := make([]byte, st.Size()-start)
	if _, err := f.ReadAt(buf, start); err != nil && len(buf) > 0 {
		return "", false
	}
	text := cleanForPrompt(string(buf))
	if start > 0 {
		// we began in the middle of something: drop the first, partial line
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
	}
	text = strings.TrimRight(text, "\n")
	all := strings.Split(text, "\n")
	if len(all) > lines {
		all, more = all[len(all)-lines:], true
	}
	out := strings.Join(all, "\n")
	if len(out) > maxBytes {
		out = out[len(out)-maxBytes:]
		for len(out) > 0 && !utf8.RuneStart(out[0]) {
			out = out[1:]
		}
		more = true
	}
	return out, more
}

var escapeSeq = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|\x1b[@-Z\\\\-_]")

// cleanForPrompt removes escape sequences, drops control characters other than
// the line break and the tab, drops invalid UTF-8, and resolves carriage returns
// (the text after the last \r of a line wins).
func cleanForPrompt(s string) string {
	s = escapeSeq.ReplaceAllString(s, "")
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		if j := strings.LastIndexByte(ln, '\r'); j >= 0 {
			if tail := strings.TrimRight(ln[j+1:], "\r"); tail != "" {
				ln = tail
			} else {
				ln = strings.ReplaceAll(ln, "\r", "")
			}
		}
		lines[i] = strings.Map(func(r rune) rune {
			if r == '\t' || (r >= 0x20 && r != 0x7f && !(r >= 0x80 && r < 0xa0)) {
				return r
			}
			return -1
		}, ln)
	}
	return strings.Join(lines, "\n")
}
