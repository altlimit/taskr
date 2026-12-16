package runner

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/altlimit/taskr/config"
)

// depOutcome is a task's state as its dependents see it.
type depOutcome int

const (
	outcomePending depOutcome = iota // not started, running, or not yet ready
	outcomeReady                     // finished successfully, or background task is ready
	outcomeFailed                    // exited with an error or could not start
)

// staggerTimeout bounds how long a dev server waits for the previous one to
// print a URL before starting anyway.
const staggerTimeout = 15 * time.Second

// ansiPattern matches terminal escape sequences, stripped before matching
// endsPattern as VS Code does.
var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

// The dependency state below lives on managedTask and is guarded by
// Runner.depMu. Every change that a waiting task may care about is followed by
// broadcastLocked, which wakes all waiters so they re-check.

// broadcastLocked wakes every goroutine waiting on dependency state.
// Caller holds r.depMu.
func (r *Runner) broadcastLocked() {
	close(r.depChanged)
	r.depChanged = make(chan struct{})
}

// lookup returns the task with the given label, or nil.
func (r *Runner) lookup(label string) *managedTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tasks[label]
}

// configOf returns the task's current config (Reload may replace it).
func (r *Runner) configOf(mt *managedTask) config.TaskConfig {
	r.mu.Lock()
	defer r.mu.Unlock()
	return mt.config
}

// request schedules a task to start once its dependencies are ready. It does
// nothing if the task is already scheduled, so a task shared by several
// dependents runs once, as in VS Code.
func (r *Runner) request(label string) {
	mt := r.lookup(label)
	if mt == nil {
		return
	}
	r.depMu.Lock()
	if mt.scheduled {
		r.depMu.Unlock()
		return
	}
	mt.scheduled = true
	gen := mt.schedGen
	r.depMu.Unlock()
	go r.schedule(mt, gen)
}

// reschedule drops any pending schedule for the task and schedules it again,
// e.g. after its config changed or it was stopped before it started.
func (r *Runner) reschedule(mt *managedTask) {
	cfg := r.configOf(mt)
	r.depMu.Lock()
	mt.schedGen++
	mt.scheduled = false
	mt.stoppedEarly = false
	mt.blocked = false
	if cfg.IsCompound() {
		mt.outcome = outcomePending
	}
	r.broadcastLocked()
	r.depMu.Unlock()
	r.request(cfg.Label)
}

// unschedule cancels a pending schedule so the task will not start on its own.
func (r *Runner) unschedule(mt *managedTask) {
	r.depMu.Lock()
	mt.schedGen++
	mt.scheduled = true // so no dependent's request starts it
	mt.stoppedEarly = true
	mt.blocked = false
	r.broadcastLocked()
	r.depMu.Unlock()
}

// schedule runs a task's dependencies and then the task, following VS Code:
// dependencies start first ("parallel": together; "sequence": one after
// another, each once the previous is ready) and the task starts only after
// all are ready. A failed dependency blocks the task; if the dependency later
// succeeds (restarted by hand or by the file watcher), the task goes ahead.
func (r *Runner) schedule(mt *managedTask, gen int) {
	cfg := r.configOf(mt)

	if len(cfg.DependsOn) > 0 {
		if cfg.DependsOrder == "sequence" {
			for _, dep := range cfg.DependsOn {
				r.request(dep)
				if !r.waitForDeps(mt, cfg, gen, []string{dep}) {
					return
				}
			}
		} else {
			for _, dep := range cfg.DependsOn {
				r.request(dep)
			}
			if !r.waitForDeps(mt, cfg, gen, cfg.DependsOn) {
				return
			}
		}
	}

	if cfg.IsCompound() {
		// A compound task has nothing to run: it is ready when its
		// dependencies are.
		r.depMu.Lock()
		if mt.schedGen == gen {
			mt.outcome = outcomeReady
			r.broadcastLocked()
		}
		r.depMu.Unlock()
		return
	}

	r.depMu.Lock()
	prevDev := mt.staggerAfter
	r.depMu.Unlock()
	if prevDev != "" && !r.waitForStagger(mt, cfg.Label, gen, prevDev) {
		return
	}

	r.depMu.Lock()
	if mt.schedGen != gen || mt.launched {
		r.depMu.Unlock()
		return
	}
	mt.launched = true
	r.depMu.Unlock()

	r.startTask(mt)
}

// waitForDeps blocks until every label in deps is ready. It returns false if
// the wait was abandoned (shutdown, or the task was rescheduled/stopped).
func (r *Runner) waitForDeps(mt *managedTask, cfg config.TaskConfig, gen int, deps []string) bool {
	lastMsg := ""
	for {
		// Read configs before taking depMu (lock order is mu, then depMu).
		depTasks := make([]*managedTask, len(deps))
		depBackground := make([]bool, len(deps))
		for i, d := range deps {
			if dt := r.lookup(d); dt != nil {
				depTasks[i] = dt
				depBackground[i] = r.configOf(dt).IsBackground
			}
		}

		var waiting, problems []string
		r.depMu.Lock()
		if mt.schedGen != gen {
			r.depMu.Unlock()
			return false
		}
		for i, dt := range depTasks {
			name := fmt.Sprintf("%q", deps[i])
			switch {
			case dt == nil:
				problems = append(problems, name+" is not loaded")
			case dt.outcome == outcomeReady:
			case dt.outcome == outcomeFailed:
				problems = append(problems, name+" failed")
			case dt.blocked:
				problems = append(problems, name+" is blocked")
			case dt.launched && depBackground[i]:
				waiting = append(waiting, name+" to be ready")
			case dt.launched:
				// Not a background task: like VS Code, wait for it to exit.
				// Long-running dependencies need "isBackground": true.
				waiting = append(waiting, name+" to finish")
			default:
				waiting = append(waiting, name)
			}
		}
		blocked := len(problems) > 0
		if mt.blocked != blocked {
			mt.blocked = blocked
			r.broadcastLocked()
		}
		changed := r.depChanged
		r.depMu.Unlock()

		if !blocked && len(waiting) == 0 {
			if lastMsg != "" && !cfg.IsCompound() {
				mt.state.SetStatus(config.StatusPending)
			}
			return true
		}

		var msg string
		if blocked {
			msg = "[taskr] blocked: " + strings.Join(problems, ", ") + " (will start once it succeeds)"
			mt.state.SetStatus(config.StatusBlocked)
		} else {
			msg = "[taskr] waiting for " + strings.Join(waiting, ", ") + "..."
			mt.state.SetStatus(config.StatusPending)
		}
		if msg != lastMsg && !cfg.IsCompound() {
			r.emitLog(cfg.Label, "stdout", msg)
		}
		lastMsg = msg

		select {
		case <-changed:
		case <-r.ctx.Done():
			return false
		}
	}
}

// waitForStagger holds a dev server until the previous dev server prints a
// URL (or fails, or staggerTimeout passes after it starts), so two dev servers
// do not race for the same port.
func (r *Runner) waitForStagger(mt *managedTask, label string, gen int, prevLabel string) bool {
	prev := r.lookup(prevLabel)
	if prev == nil {
		return true
	}
	var deadline <-chan time.Time
	for {
		r.depMu.Lock()
		if mt.schedGen != gen {
			r.depMu.Unlock()
			return false
		}
		launched, seen, outcome, blocked := prev.launched, prev.urlSeen, prev.outcome, prev.blocked
		changed := r.depChanged
		r.depMu.Unlock()

		switch {
		case seen:
			r.emitLog(label, "stdout", fmt.Sprintf("[taskr] %q is ready, starting...", prevLabel))
			return true
		case outcome == outcomeFailed || blocked:
			return true
		case launched && deadline == nil:
			r.emitLog(label, "stdout", fmt.Sprintf("[taskr] waiting for %q to be ready before starting...", prevLabel))
			deadline = time.After(staggerTimeout)
		}

		select {
		case <-changed:
		case <-deadline:
			r.emitLog(label, "stdout", fmt.Sprintf("[taskr] timed out waiting for %q, starting...", prevLabel))
			return true
		case <-r.ctx.Done():
			return false
		}
	}
}

// beginRun records that a new run of the task has started and returns its id.
// Output and exit events from older runs are ignored.
func (r *Runner) beginRun(mt *managedTask) int {
	r.depMu.Lock()
	defer r.depMu.Unlock()
	mt.launched = true
	mt.runID++
	mt.outcome = outcomePending
	mt.urlSeen = false
	r.broadcastLocked()
	return mt.runID
}

// setOutcome records the result of the given run, if it is still current.
func (r *Runner) setOutcome(mt *managedTask, runID int, o depOutcome) {
	r.depMu.Lock()
	defer r.depMu.Unlock()
	if mt.runID != runID || mt.outcome == o {
		return
	}
	mt.outcome = o
	r.broadcastLocked()
}

// isCurrentRun reports whether runID is the task's latest run.
func (r *Runner) isCurrentRun(mt *managedTask, runID int) bool {
	r.depMu.Lock()
	defer r.depMu.Unlock()
	return mt.runID == runID
}

// onOutputLine handles readiness signals in a line of task output: the first
// URL (dev-server staggering) and a background task's endsPattern.
func (r *Runner) onOutputLine(mt *managedTask, runID int, label, line string) {
	found := r.extractURLs(label, line)

	r.depMu.Lock()
	defer r.depMu.Unlock()
	if mt.runID != runID {
		return
	}
	changed := false
	if found && !mt.urlSeen {
		mt.urlSeen = true
		changed = true
	}
	if mt.endsRe != nil && mt.outcome == outcomePending &&
		mt.endsRe.MatchString(ansiPattern.ReplaceAllString(line, "")) {
		mt.outcome = outcomeReady
		changed = true
	}
	if changed {
		r.broadcastLocked()
	}
}

// compileEndsPattern compiles a background task's endsPattern. VS Code
// patterns are JavaScript regexps; one Go cannot compile is reported and the
// task falls back to being ready once it starts.
func (r *Runner) compileEndsPattern(cfg config.TaskConfig) *regexp.Regexp {
	if !cfg.IsBackground || cfg.EndsPattern == "" {
		return nil
	}
	re, err := regexp.Compile(cfg.EndsPattern)
	if err != nil {
		r.emitLog(cfg.Label, "stderr", fmt.Sprintf("[taskr] warning: cannot use problemMatcher endsPattern %q (%v); dependents will start once this task starts", cfg.EndsPattern, err))
		return nil
	}
	return re
}
