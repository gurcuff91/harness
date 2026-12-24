//go:build unix

package tools

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// waitExit runs StartBackground and returns its handle plus a channel with the
// result the supervisor reports when the process ends.
func startTask(t *testing.T, cwd, command string) (*BackgroundProc, chan TaskExit) {
	t.Helper()
	ch := make(chan TaskExit, 1)
	p, err := StartBackground(cwd, command, func(e TaskExit) { ch <- e })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Kill() })
	return p, ch
}

func gotExit(t *testing.T, ch chan TaskExit, within time.Duration) TaskExit {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(within):
		t.Fatalf("the supervisor reported nothing within %v", within)
	}
	return TaskExit{}
}

// taskBase makes every sleep duration these tests use unique to THIS run: a
// process an earlier run left behind with the same command line (a killed
// test, a mutant) must never be taken for this run's children.
var taskBase = 30000 + os.Getpid()%9000*10

func taskTag(i int) string { return strconv.Itoa(taskBase + i) }

// aliveTag reports whether a process whose command line is EXACTLY tag is
// running (pgrep -x matches the whole name, -f the whole command line): a prefix
// match would take "sleep 7101" for "sleep 71010", or for a test binary whose
// arguments mention it.
func aliveTag(tag string) bool {
	out, _ := exec.Command("pgrep", "-f", "-x", tag).Output()
	return strings.TrimSpace(string(out)) != ""
}

// A command that ends on its own is reported with its exit code, once, and the
// log holds what it printed.
func TestTaskReportsTheExitCode(t *testing.T) {
	for want, cmd := range map[int]string{0: "echo hello", 3: "echo oops >&2; exit 3"} {
		p, ch := startTask(t, t.TempDir(), cmd)
		e := gotExit(t, ch, 5*time.Second)
		if e.Signaled || e.Code != want {
			t.Errorf("%q: exit = %+v, want code %d, not signaled", cmd, e, want)
		}
		b, _ := os.ReadFile(p.LogPath)
		if !strings.Contains(string(b), "hello") && want == 0 || !strings.Contains(string(b), "oops") && want == 3 {
			t.Errorf("%q: the log lacks the output: %q", cmd, b)
		}
		select {
		case e2 := <-ch:
			t.Errorf("reported twice: %+v", e2)
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// kill <pid> on a task kills what it started too: the supervisor takes the
// group of a process that dies by a signal. This is what the tool tells the
// model to do, and it used to leave the children running.
func TestKillingATaskKillsItsChildren(t *testing.T) {
	// SIGINT is not here on purpose: a non-interactive bash with a child running
	// IGNORES it (measured), so the process never dies and there is nothing to
	// supervise. TERM, KILL and HUP are what end it.
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL, syscall.SIGHUP} {
		tag := int(sig)
		p, ch := startTask(t, t.TempDir(), "sleep "+taskTag(tag)+" & sleep "+taskTag(tag+100)+"; wait")
		time.Sleep(500 * time.Millisecond)
		if !aliveTag("sleep "+taskTag(tag)) || !aliveTag("sleep "+taskTag(tag+100)) {
			t.Fatalf("%v: the children never started", sig)
		}
		if err := syscall.Kill(p.PID, sig); err != nil {
			t.Fatal(err)
		}
		e := gotExit(t, ch, 5*time.Second)
		if !e.Signaled || e.Signal == "" {
			t.Errorf("%v: exit = %+v, want signaled", sig, e)
		}
		time.Sleep(300 * time.Millisecond)
		if aliveTag("sleep "+taskTag(tag)) || aliveTag("sleep "+taskTag(tag+100)) {
			t.Errorf("%v: a child survived the kill", sig)
		}
	}
}

// A command that ENDS ON ITS OWN and leaves something running (a server it
// started) must not have it destroyed: only a death by signal takes the group.
func TestATaskThatExitsLeavesWhatItStarted(t *testing.T) {
	_, ch := startTask(t, t.TempDir(), "sleep "+taskTag(300)+" & echo started")
	e := gotExit(t, ch, 5*time.Second)
	defer exec.Command("pkill", "-9", "-f", "sleep "+taskTag(300)).Run()
	if e.Signaled || e.Code != 0 {
		t.Fatalf("exit = %+v", e)
	}
	time.Sleep(300 * time.Millisecond)
	if !aliveTag("sleep " + taskTag(300)) {
		t.Error("a process the command left running was killed although the command exited by itself")
	}
}

// Kill (the session closing, the agent closing) takes the whole tree whatever
// the process is doing, is idempotent, and the supervisor reports it once.
func TestKillStopsTheWholeTreeAndIsIdempotent(t *testing.T) {
	p, ch := startTask(t, t.TempDir(), "sleep "+taskTag(400)+" & sleep "+taskTag(401)+"; wait")
	time.Sleep(500 * time.Millisecond)
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := p.Kill(); err != nil {
		t.Errorf("a second Kill: %v", err)
	}
	e := gotExit(t, ch, 5*time.Second)
	if !e.Signaled {
		t.Errorf("exit = %+v, want signaled", e)
	}
	time.Sleep(300 * time.Millisecond)
	if aliveTag("sleep "+taskTag(400)) || aliveTag("sleep "+taskTag(401)) {
		t.Error("Kill left a child running")
	}
	// Kill on a task that already ended is a no-op, not an error
	q, qch := startTask(t, t.TempDir(), "true")
	gotExit(t, qch, 5*time.Second)
	if err := q.Kill(); err != nil {
		t.Errorf("Kill after the end: %v", err)
	}
}

// Kill reaches grandchildren that started their own process group, as long as
// they stay in the task's SESSION (the group id alone would miss them).
func TestTheTaskLeadsItsOwnSession(t *testing.T) {
	p, _ := startTask(t, t.TempDir(), "sleep "+taskTag(500))
	time.Sleep(300 * time.Millisecond)
	if sid, err := syscall.Getsid(p.PID); err != nil || sid != p.PID {
		t.Errorf("session of the task = %d (err %v), want its own pid %d", sid, err, p.PID)
	}
}

// The exit callback runs on its own goroutine: a slow callback never blocks the
// reaping, and StartBackground returns at once.
func TestStartBackgroundReturnsAtOnce(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)
	start := time.Now()
	p, err := StartBackground(t.TempDir(), "sleep 0.2", func(TaskExit) { time.Sleep(300 * time.Millisecond); wg.Done() })
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("StartBackground took %v", time.Since(start))
	}
	if p.PID == 0 || p.LogPath == "" {
		t.Errorf("no pid or log: %+v", p)
	}
	wg.Wait()
}
