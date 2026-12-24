package agent

import (
	"context"
	"fmt"
	"html"
	"sync"
	"time"

	"github.com/gurcuff91/harness/agent/tools"
	"github.com/gurcuff91/harness/internal/names"
	"github.com/gurcuff91/harness/types"
)

// maxLiveTasks is how many background tasks one session may have running at
// once. A task is an OS process, not a model: it costs a process-table entry,
// not tokens, so the cap is higher than the sub-agents'.
const maxLiveTasks = 20

// taskOrigin is the origin of the prompt that tells the model a task ended.
const taskOrigin = "task"

// taskShutdownWait bounds how long Close waits for the killed tasks' supervisors
// to report, so a process that will not die cannot hold Close.
const taskShutdownWait = 5 * time.Second

// Task is a background command a session has running: a Bash call with
// background:true. It lives as long as its SESSION (never as long as the turn
// that started it), and dies with it.
type Task struct {
	// Name is the generated name that identifies it in notices and listings.
	Name string `json:"name"`
	// PID is the process id; it leads the task's own session.
	PID int `json:"pid"`
	// Log is the temp file that receives its stdout and stderr.
	Log string `json:"log"`
	// StartedAt is when it was launched, in UTC.
	StartedAt time.Time `json:"started_at"`
}

// taskSet is a session's registry of live tasks. Its own small mutex is never
// s.mu, so it is safe from inside a turn and from any goroutine.
type taskSet struct {
	mu      sync.Mutex
	live    []*liveTask // in launch order
	closing bool        // set by shutdown: nothing new may start
	wg      sync.WaitGroup
}

type liveTask struct {
	Task
	proc *tools.BackgroundProc
	// cancelled is set when the session is closing: the end of this task is then
	// reported as cancelled, whatever signal ended it.
	cancelled bool
}

// Tasks returns the live background tasks in launch order. Never nil; safe to
// call from anywhere (it never takes s.mu).
func (s *Session) Tasks() []Task {
	s.tasks.mu.Lock()
	defer s.tasks.mu.Unlock()
	out := make([]Task, 0, len(s.tasks.live))
	for _, t := range s.tasks.live {
		out = append(out, t.Task)
	}
	return out
}

// detail is the list for SessionDetail: nil when empty, so the field is omitted.
func (ts *taskSet) detail() []Task {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.live) == 0 {
		return nil
	}
	out := make([]Task, 0, len(ts.live))
	for _, t := range ts.live {
		out = append(out, t.Task)
	}
	return out
}

// pickTaskNameLocked draws a name not used by a live task (see
// pickSubagentNameLocked). Caller holds s.tasks.mu.
func (s *Session) pickTaskNameLocked() string {
	used := make(map[string]bool, len(s.tasks.live))
	for _, t := range s.tasks.live {
		used[t.Name] = true
	}
	base := ""
	for i := 0; i < 64; i++ {
		base = names.Random()
		if !used[base] {
			return base
		}
	}
	for n := 2; ; n++ {
		if cand := fmt.Sprintf("%s-%d", base, n); !used[cand] {
			return cand
		}
	}
}

// launchTask starts command in the background and returns the task at once. When
// the process ends, the supervisor (tools.StartBackground) reports it to
// finishTask. Stop() leaves it alone; Close() kills it.
func (s *Session) launchTask(command string) (Task, error) {
	if s.lifeCtx == nil {
		return Task{}, fmt.Errorf("this session cannot run background tasks")
	}
	s.tasks.mu.Lock()
	if s.tasks.closing || s.lifeCtx.Err() != nil {
		s.tasks.mu.Unlock()
		return Task{}, fmt.Errorf("the session is closing")
	}
	if len(s.tasks.live) >= maxLiveTasks {
		s.tasks.mu.Unlock()
		return Task{}, fmt.Errorf("too many background tasks running (%d): wait for one to finish or kill one", maxLiveTasks)
	}
	name := s.pickTaskNameLocked()
	lt := &liveTask{}
	lt.Name = name
	// Reserve the slot BEFORE the process exists, so the cap and the names hold
	// under concurrent launches; it is filled in (or removed) right after.
	s.tasks.live = append(s.tasks.live, lt)
	s.tasks.wg.Add(1)
	s.tasks.mu.Unlock()

	proc, err := tools.StartBackground(s.cwd, command, func(exit tools.TaskExit) { s.finishTask(lt, exit) })
	if err != nil {
		s.tasks.mu.Lock()
		s.removeTaskLocked(lt)
		s.tasks.mu.Unlock()
		s.tasks.wg.Done()
		return Task{}, err
	}
	s.tasks.mu.Lock()
	lt.proc = proc
	lt.PID, lt.Log, lt.StartedAt = proc.PID, proc.LogPath, time.Now().UTC()
	task := lt.Task
	closing := s.tasks.closing
	s.tasks.mu.Unlock()
	s.emit(types.Event{Type: types.EventTaskStart, Task: task.Name, TaskPID: task.PID, TaskLog: task.Log})
	if closing { // the session began closing while this process was starting
		_ = proc.Kill()
	}
	return task, nil
}

func (s *Session) removeTaskLocked(lt *liveTask) {
	for i, t := range s.tasks.live {
		if t == lt {
			s.tasks.live = append(s.tasks.live[:i:i], s.tasks.live[i+1:]...)
			return
		}
	}
}

// finishTask runs on the supervisor's goroutine when a task's process ended, in
// this order: it leaves the live list; the stop is announced; and ONLY if it
// ended by itself (an exit code), the model is told with a prompt. A task a
// signal ended (the model's own `kill`, the system) sends no prompt — a prompt
// costs a turn and the model knows what it did — and one cancelled by a closing
// session sends nothing either: nobody is left to read it. Frontends hear
// task_stop in every case.
func (s *Session) finishTask(lt *liveTask, exit tools.TaskExit) {
	defer s.tasks.wg.Done()
	s.tasks.mu.Lock()
	cancelled := lt.cancelled
	task := lt.Task
	s.removeTaskLocked(lt)
	s.tasks.mu.Unlock()

	result := types.TaskExited
	switch {
	case cancelled:
		result = types.TaskCancelled
	case exit.Signaled:
		result = types.TaskKilled
	}
	s.emit(types.Event{Type: types.EventTaskStop, Task: task.Name, TaskPID: task.PID, TaskLog: task.Log, TaskResult: result, TaskExit: exit.Code})
	if result != types.TaskExited {
		return
	}
	s.Prompt(context.Background(), taskNotice(task.Name, exit.Code, task.Log),
		PromptWithOrigin(taskOrigin+":"+task.Name),
		PromptWithDisplayText(taskDisplay(task.Name, exit.Code, time.Since(task.StartedAt))))
}

// taskNotice is the prompt that tells the model a task ended by itself: the name,
// the exit code and where its output is. It never carries the output, so nothing
// a process printed can reach the model through it; name and path are attributes.
func taskNotice(name string, code int, log string) string {
	return fmt.Sprintf(`<task name="%s" exit="%d" log="%s">`+"\n"+`The background task ended.`+"\n"+`</task>`,
		html.EscapeString(name), code, html.EscapeString(log))
}

// taskDisplay is the one line a screen shows for a notice: `task:<name> exit 0
// (12s)`, and `failed` when the code is not 0, so a person sees at a glance.
func taskDisplay(name string, code int, took time.Duration) string {
	state := fmt.Sprintf("exit %d", code)
	if code != 0 {
		state += " (failed)"
	}
	return fmt.Sprintf("%s:%s %s (%s)", taskOrigin, name, state, took.Round(time.Second))
}

// cancelTasks refuses new tasks and kills every live one with its whole tree.
// Idempotent.
func (s *Session) cancelTasks() {
	s.tasks.mu.Lock()
	s.tasks.closing = true
	procs := make([]*tools.BackgroundProc, 0, len(s.tasks.live))
	for _, t := range s.tasks.live {
		t.cancelled = true
		if t.proc != nil {
			procs = append(procs, t.proc)
		}
	}
	s.tasks.mu.Unlock()
	for _, p := range procs {
		_ = p.Kill()
	}
}

// shutdownTasks kills every live task and waits (bounded) for each supervisor to
// report, so every task_stop is emitted while the handler, channels and watchers
// still exist, and Tasks() is empty afterwards.
func (s *Session) shutdownTasks() {
	s.cancelTasks()
	waited := make(chan struct{})
	go func() { s.tasks.wg.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(taskShutdownWait):
	}
}
