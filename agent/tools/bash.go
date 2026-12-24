package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/gurcuff91/harness/types"
)

const bashTimeout = 30 * time.Second

type bashInput struct {
	Command    string `json:"command" validate:"required"`
	Timeout    int    `json:"timeout,omitempty"`
	Background bool   `json:"background,omitempty"`
	Name       string `json:"name,omitempty"`
}

// BackgroundTask is a command Bash launched with background:true, as the owner
// of the launcher (a session) knows it.
type BackgroundTask struct {
	Name string
	PID  int
	Log  string
}

// TaskLauncher starts command as a background task and returns it at once. A
// session provides one so it can supervise the process, tell its frontends and
// the model when it ends, and stop it when the session closes.
type TaskLauncher func(name, command string) (BackgroundTask, error)

// CommandObserver is told every command Bash is about to run (foreground or
// background), before it starts. A session uses it to notice a `kill <pid>` of
// one of its own tasks: that end is the model's doing, and needs no notice.
type CommandObserver func(command string)

// Bash returns the Bash tool. cwd is the session's logical working directory —
// the command runs with it as its process working directory (cmd.Dir), so a
// relative path a command references (e.g. `cat file.txt`) resolves against
// the session's cwd, not the hosting OS process's real one. A command run with
// background:true is detached and returns its PID and log at once, and nobody
// is told when it ends; BashWithTasks is the same tool with that supervised.
func Bash(cwd string) Tool { return BashWithTasks(cwd, nil) }

// BashObserved is BashWithTasks that also tells observe each command first.
func BashObserved(cwd string, launch TaskLauncher, observe CommandObserver) Tool {
	t := BashWithTasks(cwd, launch)
	inner := t.Execute
	t.Execute = func(ctx context.Context, input json.RawMessage) (string, error) {
		var a bashInput
		if json.Unmarshal(input, &a) == nil && observe != nil && a.Command != "" {
			observe(a.Command)
		}
		return inner(ctx, input)
	}
	return t
}

// BashWithTasks is Bash with background commands handed to launch: they become
// tasks the caller supervises (see TaskLauncher). With a nil launch it is Bash.
func BashWithTasks(cwd string, launch TaskLauncher) Tool {
	return Tool{
		Def: types.ToolDef{
			Name:        "Bash",
			Description: "Run a shell command: builds, git, grep/find, installs, system tasks. Do NOT use it to read, write or edit files (use Read, Write, Edit) or for HTTP requests (use Fetch).\n\nOutput is truncated to the last 2000 lines or 50KB; the full output is then saved to a temp file whose path is shown.",
			InputSchema: json.RawMessage(`{
	"type": "object",
	"properties": {
		"command": {
			"type": "string",
			"description": "The command"
		},
		"timeout": {
			"type": "integer",
			"description": "Seconds (default 30); raise it for slow commands. Ignored with background."
		},
		"name": {
			"type": "string",
			"description": "With background: a name for the task (letters, digits, . _ -; up to 40) so you can tell several apart. Default: a generated one."
		},
		"background": {
			"type": "boolean",
			"description": "Run it as a background task: returns at once with its name, PID and a log path; you are told when it ends (see \"Background tasks\" in your instructions). No timeout applies."
		}
	},
	"required": [
		"command"
	]
}`),
		},
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			var args bashInput
			if err := json.Unmarshal(input, &args); err != nil {
				return fmt.Sprintf("Error parsing input: %v", err), err
			}
			if err := requireFields(&args); err != nil {
				return err.Error(), err
			}
			if args.Background {
				if launch != nil {
					task, err := launch(strings.TrimSpace(args.Name), args.Command)
					if err != nil {
						return fmt.Sprintf("Error starting the background task: %v", err), err
					}
					return fmt.Sprintf("Started task %s.\n  PID: %d\n  Log: %s", task.Name, task.PID, task.Log), nil
				}
				return runBashBackground(cwd, args.Command)
			}

			timeout := bashTimeout
			if args.Timeout > 0 {
				timeout = time.Duration(args.Timeout) * time.Second
			}

			cmd := exec.Command("bash", "-c", args.Command)
			cmd.Dir = cwd
			// Run in its own process group so a timeout can kill the WHOLE tree,
			// not just the direct `bash` child. Without this, background jobs
			// (`cmd &`, nohup) survive, keep the output pipe open, and make the
			// wait block far past the timeout (see setProcessGroup per-OS).
			setProcessGroup(cmd)

			var buf bytes.Buffer
			cmd.Stdout = &buf
			cmd.Stderr = &buf

			start := time.Now()
			if err := cmd.Start(); err != nil {
				return fmt.Sprintf("Error starting command: %v", err), err
			}

			// Wait in a goroutine so we can race it against the timeout / ctx.
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()

			var (
				runErr    error
				timedOut  bool
				cancelled bool
			)
			select {
			case runErr = <-done:
				// Completed on its own.
			case <-time.After(timeout):
				timedOut = true
				killProcessGroup(cmd) // kill the whole tree, then reap
				<-done
			case <-ctx.Done():
				cancelled = true
				killProcessGroup(cmd)
				<-done
			}
			_ = time.Since(start)

			result := strings.TrimSpace(buf.String())
			result = ApplyTruncation("bash", result, false)

			if timedOut {
				// Bash is the deliberate exception to the "no partial on timeout"
				// rule the other tools follow: its partial is raw PROCESS output
				// (the test that hung, the build step that never returned), which
				// is self-contained and genuinely diagnostic — unlike an LLM
				// sub-agent cut off mid-reasoning. So we keep the partial AND make
				// the header actionable.
				err := fmt.Errorf("timeout after %v", timeout)
				return fmt.Sprintf("Timeout after %v — retry with a larger 'timeout', or 'background: true' for a long-running process. Partial output below:\n%s", timeout, result), err
			}
			if cancelled {
				return "(stopped)", ctx.Err()
			}
			if runErr != nil {
				return fmt.Sprintf("Exit error: %v\n%s", runErr, result), runErr
			}
			if result == "" {
				return "(no output)", nil
			}
			return result, nil
		},
	}
}

// reapInBackground waits for an already-started child in a goroutine, so the
// kernel can discard its process-table entry the moment it exits instead of
// leaving a zombie until this process dies. Use it for every child that is
// started and not otherwise waited on. The error is deliberately dropped: nobody
// is waiting on the result, and a non-zero exit of a background job is its own
// business (it is visible in the job's log).
func reapInBackground(cmd *exec.Cmd) {
	go func() { _ = cmd.Wait() }()
}

// runBashBackground launches the command fully detached: a new session (via
// setDetached, per-OS) so it survives the tool-call's process-group teardown,
// with stdout/stderr redirected to a temp log file and stdin from /dev/null.
// It does NOT wait — it returns immediately with the PID and log path so the
// agent can monitor (read the log) or stop it later (kill <pid>). No timeout
// applies. This replaces the fragile "setsid/nohup &" dance callers had to hand-
// roll (setsid(1) doesn't even exist on macOS).
func runBashBackground(cwd, command string) (string, error) {
	logFile, err := os.CreateTemp("", "harness-bg-*.log")
	if err != nil {
		return fmt.Sprintf("Error creating log file: %v", err), err
	}
	logPath := logFile.Name()

	cmd := exec.Command("bash", "-c", command)
	cmd.Dir = cwd
	if err := setDetached(cmd); err != nil { // new session — escapes the caller's group
		logFile.Close()
		os.Remove(logPath)
		return fmt.Sprintf("Background not available: %v", err), err
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Stdin = nil

	if err := cmd.Start(); err != nil {
		logFile.Close()
		return fmt.Sprintf("Error starting background command: %v", err), err
	}
	pid := cmd.Process.Pid
	// The child holds its own fd to the log; we can close ours.
	logFile.Close()
	// Reap the child when it exits. The command is detached (own session) and the
	// tool returns right away, but the process is still OUR child: when it
	// terminates the kernel keeps its table entry as a zombie until its parent
	// wait()s. Release() only drops Go's handle and never waits, so every finished
	// background command used to stay <defunct> for the life of the server —
	// harmless in memory, but each one holds a PID until the table runs out. The
	// goroutine ends when the child does (immediately for a short command, at
	// kill/exit for a long one), so it neither leaks nor delays the tool's return.
	reapInBackground(cmd)

	return fmt.Sprintf("Started in background:\n  PID: %d\n  Log: %s\nStop with: kill %d  ·  Check progress by reading the log.", pid, logPath, pid), nil
}
