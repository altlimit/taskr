package runner

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/altlimit/taskr/config"
)

// urlPattern matches common URL patterns in log output.
var urlPattern = regexp.MustCompile(`https?://[^\s"'\x60\x29\x5d>]+`)

// CapturedURL holds a URL found in task output.
type CapturedURL struct {
	TaskLabel string
	URL       string
}

// Runner manages the lifecycle of all tasks.
type Runner struct {
	tasks       map[string]*managedTask
	taskOrder   []string
	hiddenTasks map[string]bool // per-task log visibility toggle
	logCh       chan config.LogLine
	urlCh       chan CapturedURL
	mu          sync.Mutex
	ctx         context.Context
	cancelAll   context.CancelFunc

	// depMu guards the dependency-scheduling fields of every managedTask;
	// depChanged is closed (and replaced) whenever one of them changes.
	depMu      sync.Mutex
	depChanged chan struct{}

	// chMu guards closing logCh/urlCh against late sends from task
	// goroutines, which would otherwise panic after Shutdown.
	chMu     sync.RWMutex
	chClosed bool
}

type managedTask struct {
	config          config.TaskConfig
	state           *config.TaskState
	cmd             *exec.Cmd
	cancel          context.CancelFunc
	logFollowCmd    *exec.Cmd          // docker compose logs -f process
	logFollowCancel context.CancelFunc // cancel for log follow context
	logFollowDone   chan struct{}      // closed when the log follow waiter exits
	mu              sync.Mutex

	// Dependency scheduling, guarded by Runner.depMu (see deps.go).
	outcome      depOutcome     // what dependents see
	blocked      bool           // waiting on a dependency that failed
	scheduled    bool           // a schedule goroutine owns starting it
	schedGen     int            // bumped to abandon a pending schedule
	launched     bool           // started at least once since (re)scheduling
	stoppedEarly bool           // stopped by the user before it started
	runID        int            // bumped on every start
	urlSeen      bool           // printed a URL during the current run
	staggerAfter string         // dev server to wait for before starting
	endsRe       *regexp.Regexp // background readiness pattern
}

// New creates a new Runner with the given task configs.
func New(configs []config.TaskConfig) *Runner {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runner{
		tasks:       make(map[string]*managedTask),
		hiddenTasks: make(map[string]bool),
		logCh:       make(chan config.LogLine, 1000),
		urlCh:       make(chan CapturedURL, 100),
		ctx:         ctx,
		cancelAll:   cancel,
		depChanged:  make(chan struct{}),
	}
	for _, c := range configs {
		mt := &managedTask{
			config: c,
			state: &config.TaskState{
				Config: c,
				Status: config.StatusPending,
			},
		}
		mt.endsRe = r.compileEndsPattern(c)
		r.tasks[c.Label] = mt
		r.taskOrder = append(r.taskOrder, c.Label)
		if c.HideLogs {
			r.hiddenTasks[c.Label] = true
		}
	}
	return r
}

// LogCh returns the channel the TUI reads log lines from.
func (r *Runner) LogCh() <-chan config.LogLine {
	return r.logCh
}

// URLCh returns the channel for auto-captured URLs.
func (r *Runner) URLCh() <-chan CapturedURL {
	return r.urlCh
}

// TaskOrder returns the labels of runnable tasks in their original order.
// Compound tasks (dependsOn only, no command) are left out: they run nothing
// and have no output of their own.
func (r *Runner) TaskOrder() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	labels := make([]string, 0, len(r.taskOrder))
	for _, l := range r.taskOrder {
		if mt := r.tasks[l]; mt != nil && !mt.config.IsCompound() {
			labels = append(labels, l)
		}
	}
	return labels
}

// GetStatus returns the status of a specific task.
func (r *Runner) GetStatus(label string) config.TaskStatus {
	if mt, ok := r.tasks[label]; ok {
		return mt.state.GetStatus()
	}
	return config.StatusPending
}

// IsHidden returns whether log output is hidden for the given task.
func (r *Runner) IsHidden(label string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hiddenTasks[label]
}

// ToggleHidden flips the hidden state for a task and returns the new state.
func (r *Runner) ToggleHidden(label string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hiddenTasks[label] = !r.hiddenTasks[label]
	return r.hiddenTasks[label]
}

// StartAll schedules the root tasks (those no other task depends on); each
// one requests its dependsOn tasks and starts once they are ready (see
// schedule), so dependencies run in the order their dependents ask for them,
// including dependsOrder "sequence". Dev server tasks (builtin watch mode) are also
// staggered: each waits for the previous one to print a URL, or a timeout,
// before starting, preventing port conflicts.
func (r *Runner) StartAll() {
	r.mu.Lock()
	labels := append([]string(nil), r.taskOrder...)
	var devServers []*managedTask
	for _, label := range labels {
		mt := r.tasks[label]
		if mt.config.WatchMode == config.WatchBuiltin && !mt.config.IsCompound() {
			devServers = append(devServers, mt)
		}
	}
	r.mu.Unlock()

	r.depMu.Lock()
	for i := 1; i < len(devServers); i++ {
		devServers[i].staggerAfter = devServers[i-1].config.Label
	}
	r.depMu.Unlock()

	for _, label := range r.rootLabels(labels) {
		r.request(label)
	}
}

// rootLabels returns the labels, in order, that no loaded task depends on.
func (r *Runner) rootLabels(labels []string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	isDep := map[string]bool{}
	for _, mt := range r.tasks {
		for _, d := range mt.config.DependsOn {
			isDep[d] = true
		}
	}
	var roots []string
	for _, l := range labels {
		if !isDep[l] {
			roots = append(roots, l)
		}
	}
	return roots
}

// needsRequest reports whether a task added by a reload must be requested
// directly: it is a root, or every task that depends on it has already
// started and so will not ask for it. Dependents still waiting were
// rescheduled with their new dependsOn and request it themselves.
func (r *Runner) needsRequest(label string) bool {
	r.mu.Lock()
	var dependents []*managedTask
	for _, mt := range r.tasks {
		for _, d := range mt.config.DependsOn {
			if d == label {
				dependents = append(dependents, mt)
				break
			}
		}
	}
	r.mu.Unlock()
	if len(dependents) == 0 {
		return true
	}
	r.depMu.Lock()
	defer r.depMu.Unlock()
	for _, mt := range dependents {
		if !mt.launched {
			return false
		}
	}
	return true
}

func (r *Runner) startTask(mt *managedTask) {
	mt.mu.Lock()
	defer mt.mu.Unlock()

	if r.ctx.Err() != nil {
		return
	}

	ctx, cancel := context.WithCancel(r.ctx)
	mt.cancel = cancel

	var cmd *exec.Cmd

	runID := r.beginRun(mt)

	var rawCmdLine string
	if mt.config.Type == "shell" {
		// Shell task: run through the task's shell, chosen and quoted the
		// way VS Code does (options.shell, else the platform default).
		inv := buildShellInvocation(mt.config, hostShellEnv())
		cmd = exec.Command(inv.Path, inv.Args...)
		rawCmdLine = inv.Raw
	} else {
		// Process task: run command directly
		cmd = exec.Command(mt.config.Command, mt.config.Args...)
	}

	// Put process in its own group so we can kill the entire tree
	setProcGroup(cmd)
	if rawCmdLine != "" {
		setRawCmdLine(cmd, rawCmdLine)
	}

	cmd.Dir = mt.config.Cwd

	// Build environment
	env := os.Environ()
	for k, v := range mt.config.Env {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}
	cmd.Env = env

	// Pipe stdout
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		r.emitLog(mt.config.Label, "stderr", fmt.Sprintf("[taskr] failed to pipe stdout: %v", err))
		mt.state.SetStatus(config.StatusErrored)
		r.setOutcome(mt, runID, outcomeFailed)
		return
	}
	// Pipe stderr
	stderr, err := cmd.StderrPipe()
	if err != nil {
		r.emitLog(mt.config.Label, "stderr", fmt.Sprintf("[taskr] failed to pipe stderr: %v", err))
		mt.state.SetStatus(config.StatusErrored)
		r.setOutcome(mt, runID, outcomeFailed)
		return
	}

	// Validate working directory exists before starting — the OS gives a
	// misleading "no such file or directory" for the shell binary when the
	// real problem is a missing cwd.
	if cmd.Dir != "" {
		if _, statErr := os.Stat(cmd.Dir); statErr != nil {
			r.emitLog(mt.config.Label, "stderr", fmt.Sprintf("[taskr] working directory does not exist: %s", cmd.Dir))
			mt.state.SetStatus(config.StatusErrored)
			r.setOutcome(mt, runID, outcomeFailed)
			return
		}
	}

	if err := cmd.Start(); err != nil {
		r.emitLog(mt.config.Label, "stderr", fmt.Sprintf("[taskr] failed to start: %v", err))
		mt.state.SetStatus(config.StatusErrored)
		r.setOutcome(mt, runID, outcomeFailed)
		return
	}
	startedAt := time.Now()
	mt.cmd = cmd
	mt.state.SetStatus(config.StatusRunning)
	r.emitLog(mt.config.Label, "stdout", fmt.Sprintf("[taskr] started (pid %d)", cmd.Process.Pid))
	if mt.config.IsBackground && mt.endsRe == nil {
		// Background task without an endsPattern: ready once started.
		r.setOutcome(mt, runID, outcomeReady)
	}
	label := mt.config.Label

	// Scan stdout and stderr in goroutines
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024) // 1MB max line
		for scanner.Scan() {
			line := scanner.Text()
			r.emitLog(label, "stdout", line)
			r.onOutputLine(mt, runID, label, line)
		}
	}()
	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(stderr)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			r.emitLog(label, "stderr", line)
			r.onOutputLine(mt, runID, label, line)
		}
	}()

	// Wait for pipes to be drained, then wait for process exit
	go func() {
		wg.Wait()
		err := cmd.Wait()
		elapsed := time.Since(startedAt)

		if !r.isCurrentRun(mt, runID) {
			// A newer run (restart) has taken over this task.
			return
		}
		if err != nil && ctx.Err() == nil {
			r.setOutcome(mt, runID, outcomeFailed)
		} else if ctx.Err() == nil {
			// Exited successfully (for docker compose "already running",
			// the services are up).
			r.setOutcome(mt, runID, outcomeReady)
		}

		if err != nil && ctx.Err() == nil {
			r.emitLog(mt.config.Label, "stderr", fmt.Sprintf("[taskr] exited with error: %v", err))
			mt.state.SetStatus(config.StatusErrored)
			r.emitLog(mt.config.Label, "stdout", "[taskr] waiting for file change or manual restart (r)...")
		} else if ctx.Err() != nil {
			// Cancelled/killed by us
			mt.state.SetStatus(config.StatusStopped)
		} else if mt.config.DockerCompose && elapsed < 5*time.Second {
			// Docker compose up exited quickly with success — services are
			// likely already running. Follow their logs instead.
			r.emitLog(mt.config.Label, "stdout", "[taskr] services already running, following logs...")
			r.startDockerComposeLogs(mt, ctx, env)
		} else {
			r.emitLog(mt.config.Label, "stdout", "[taskr] exited successfully")
			mt.state.SetStatus(config.StatusStopped)
		}
	}()
}

// extractURLs scans a log line for URLs and sends them to the URL channel.
// It reports whether any URL was found.
func (r *Runner) extractURLs(label string, line string) bool {
	matches := urlPattern.FindAllString(line, -1)
	for _, u := range matches {
		// Clean trailing punctuation
		u = strings.TrimRight(u, ".,;:!?)")
		r.chMu.RLock()
		if !r.chClosed {
			select {
			case r.urlCh <- CapturedURL{TaskLabel: label, URL: u}:
			default:
				// Channel full, drop
			}
		}
		r.chMu.RUnlock()
	}
	return len(matches) > 0
}

func (r *Runner) emitLog(label, stream, content string) {
	r.chMu.RLock()
	defer r.chMu.RUnlock()
	if r.chClosed {
		return
	}
	select {
	case r.logCh <- config.LogLine{
		TaskLabel: label,
		Content:   content,
		Stream:    stream,
		Timestamp: time.Now(),
	}:
	default:
		// Channel full, drop oldest would require ring buffer — for now just drop
	}
}

// Log emits a message into the shared log channel under the given task label.
// Use label "taskr" for system-level messages.
func (r *Runner) Log(label, content string) {
	r.emitLog(label, "stdout", content)
}

// RestartTask kills and restarts a single task.
func (r *Runner) RestartTask(label string) {
	mt := r.lookup(label)
	if mt == nil || r.configOf(mt).IsCompound() {
		return
	}

	r.depMu.Lock()
	launched, stoppedEarly := mt.launched, mt.stoppedEarly
	r.depMu.Unlock()
	if !launched {
		// Not started yet. Restarting must not let it jump ahead of its
		// dependencies (or of its turn in a "sequence"), so only a task the
		// user stopped before it started is scheduled again.
		if stoppedEarly {
			r.reschedule(mt)
		} else {
			r.emitLog(label, "stdout", "[taskr] not started yet: it starts when its dependencies are ready")
		}
		return
	}

	r.emitLog(label, "stdout", "[taskr] restarting...")
	mt.state.SetStatus(config.StatusRestarting)

	if mt.config.DockerCompose {
		// Docker compose: down then up for a clean restart
		r.stopDockerCompose(mt, "down")
		time.Sleep(200 * time.Millisecond)
		go r.startTask(mt)
	} else {
		// Kill existing
		r.killTask(mt)

		// Small delay to let the process fully exit
		time.Sleep(100 * time.Millisecond)

		// Restart
		go r.startTask(mt)
	}
}

// Reload applies a new set of task configs without restarting the process.
// Tasks that no longer exist are stopped. New tasks are started. Tasks whose
// configs have changed are restarted. The TUI channels remain open throughout.
func (r *Runner) Reload(newConfigs []config.TaskConfig) {
	// Build a lookup for new configs
	newMap := make(map[string]config.TaskConfig, len(newConfigs))
	for _, c := range newConfigs {
		newMap[c.Label] = c
	}

	// Collect work under the lock — no blocking calls while holding it.
	r.mu.Lock()
	var toStop []struct {
		label string
		mt    *managedTask
	}
	for label, mt := range r.tasks {
		if _, exists := newMap[label]; !exists {
			toStop = append(toStop, struct {
				label string
				mt    *managedTask
			}{label, mt})
		}
	}

	var toRestart []*managedTask
	var toStart []*managedTask
	for _, c := range newConfigs {
		c := c
		if mt, exists := r.tasks[c.Label]; exists {
			if fmt.Sprintf("%+v", mt.config) != fmt.Sprintf("%+v", c) {
				mt.config = c
				mt.state.Config = c
				re := r.compileEndsPattern(c)
				r.depMu.Lock()
				mt.endsRe = re
				r.depMu.Unlock()
				toRestart = append(toRestart, mt)
			}
		} else {
			mt := &managedTask{
				config: c,
				state: &config.TaskState{
					Config: c,
					Status: config.StatusPending,
				},
			}
			mt.endsRe = r.compileEndsPattern(c)
			r.tasks[c.Label] = mt
			r.taskOrder = append(r.taskOrder, c.Label)
			toStart = append(toStart, mt)
		}
	}
	r.mu.Unlock()

	// Stop removed tasks and clean them up.
	for _, item := range toStop {
		r.emitLog(item.label, "stdout", "[taskr] task removed by config reload, stopping...")
		r.killTask(item.mt)
		r.mu.Lock()
		delete(r.tasks, item.label)
		for i, l := range r.taskOrder {
			if l == item.label {
				r.taskOrder = append(r.taskOrder[:i], r.taskOrder[i+1:]...)
				break
			}
		}
		r.mu.Unlock()
	}
	if len(toStop) > 0 {
		// Wake tasks that were waiting on a removed task.
		r.depMu.Lock()
		r.broadcastLocked()
		r.depMu.Unlock()
	}

	for _, mt := range toRestart {
		r.depMu.Lock()
		launched, waiting := mt.launched, mt.scheduled && !mt.stoppedEarly
		r.depMu.Unlock()
		if !launched {
			// Not running yet. If it is waiting on its dependencies, wait
			// again with the new dependsOn; otherwise whoever requests it
			// later reads the new config.
			if waiting {
				r.reschedule(mt)
			}
			continue
		}
		r.emitLog(mt.config.Label, "stdout", "[taskr] config changed, restarting...")
		r.RestartTask(mt.config.Label)
	}
	for _, mt := range toStart {
		if !mt.config.IsCompound() {
			r.emitLog(mt.config.Label, "stdout", "[taskr] new task added by config reload, starting...")
		}
		if r.needsRequest(mt.config.Label) {
			r.request(mt.config.Label)
		}
	}
}

// RestartAll stops every task and runs them all again in dependency order.
func (r *Runner) RestartAll() {
	r.mu.Lock()
	labels := append([]string(nil), r.taskOrder...)
	r.mu.Unlock()

	// Stop everything first, in parallel, so no task restarts against a
	// dependency that is still on its old run.
	var wg sync.WaitGroup
	for _, label := range labels {
		mt := r.lookup(label)
		if mt == nil || mt.config.IsCompound() {
			continue
		}
		r.depMu.Lock()
		launched := mt.launched
		r.depMu.Unlock()
		r.emitLog(label, "stdout", "[taskr] restarting...")
		mt.state.SetStatus(config.StatusRestarting)
		if !launched {
			continue
		}
		wg.Add(1)
		go func(mt *managedTask) {
			defer wg.Done()
			if mt.config.DockerCompose {
				r.stopDockerCompose(mt, "down")
			} else {
				r.killTask(mt)
			}
		}(mt)
	}
	wg.Wait()

	// Forget all previous runs and schedules, then start over.
	r.depMu.Lock()
	for _, label := range labels {
		if mt := r.tasks[label]; mt != nil {
			mt.schedGen++
			mt.runID++
			mt.scheduled = false
			mt.launched = false
			mt.blocked = false
			mt.urlSeen = false
			mt.outcome = outcomePending
		}
	}
	r.broadcastLocked()
	r.depMu.Unlock()

	time.Sleep(100 * time.Millisecond)
	r.StartAll()
}

// StopTask stops a single task.
func (r *Runner) StopTask(label string) {
	mt := r.lookup(label)
	if mt == nil || r.configOf(mt).IsCompound() {
		return
	}
	r.depMu.Lock()
	launched := mt.launched
	r.depMu.Unlock()
	if !launched {
		// Still waiting for dependencies: just don't start it.
		r.unschedule(mt)
		mt.state.SetStatus(config.StatusStopped)
		r.emitLog(label, "stdout", "[taskr] stopped before starting (press r to schedule it again)")
		return
	}
	r.emitLog(label, "stdout", "[taskr] stopping...")
	if mt.config.DockerCompose {
		r.stopDockerCompose(mt, "stop")
	} else {
		r.killTask(mt)
	}
	mt.state.SetStatus(config.StatusStopped)
}

// StopAll stops all tasks.
func (r *Runner) StopAll() {
	for _, label := range r.taskOrder {
		r.StopTask(label)
	}
}

func (r *Runner) killTask(mt *managedTask) {
	mt.mu.Lock()
	defer mt.mu.Unlock()

	if mt.cancel != nil {
		mt.cancel()
	}

	if mt.cmd == nil || mt.cmd.Process == nil {
		return
	}

	// Step 1: Send graceful signal (SIGTERM on Unix, CTRL_BREAK on Windows)
	if err := signalProcessGroup(mt.cmd); err != nil {
		// If signaling fails, go straight to force kill
		killProcessGroup(mt.cmd)
		mt.cmd.Wait()
		return
	}

	// Step 2: Wait for the process to exit gracefully
	done := make(chan struct{})
	go func() {
		mt.cmd.Wait()
		close(done)
	}()

	select {
	case <-done:
		// Process exited gracefully
		return
	case <-time.After(gracefulShutdownTimeout):
		// Step 3: Force kill after timeout
		r.emitLog(mt.config.Label, "stderr", "[taskr] process did not exit gracefully, force killing...")
		killProcessGroup(mt.cmd)
		<-done // wait for Wait() to complete after kill
	}
}

// Shutdown gracefully stops everything.
func (r *Runner) Shutdown() {
	r.cancelAll()
	for _, mt := range r.tasks {
		if mt.config.DockerCompose {
			r.stopDockerCompose(mt, "stop")
		} else {
			r.killTask(mt)
		}
	}
	r.chMu.Lock()
	r.chClosed = true
	close(r.logCh)
	close(r.urlCh)
	r.chMu.Unlock()
}

// resolveComposeCommand returns the compose base command to use for lifecycle
// subcommands (logs/stop/down) for the given task. If the task command uses
// podman-compose, it stays on podman-compose. Otherwise it tries "docker compose"
// (v2 plugin) first, then falls back to "docker-compose" (legacy).
func resolveComposeCommand(mt *managedTask) (string, []string) {
	fullCmd := mt.config.Command
	if len(mt.config.Args) > 0 {
		fullCmd += " " + strings.Join(mt.config.Args, " ")
	}
	if strings.Contains(strings.ToLower(fullCmd), "podman-compose") {
		return "podman-compose", nil
	}
	// Try docker compose (v2 plugin)
	cmd := exec.Command("docker", "compose", "version")
	cmd.Dir = mt.config.Cwd
	if err := cmd.Run(); err == nil {
		return "docker", []string{"compose"}
	}
	// Fallback to docker-compose (legacy)
	return "docker-compose", nil
}

// stopDockerCompose neutralizes the original `up` process waiter and any active
// log follow, then runs the given compose subcommand (e.g. "stop", "down") to
// bring the services down. Cancelling the task context ensures the original
// `up` waiter goroutine treats the resulting exit as an intentional stop rather
// than spuriously starting a log follow.
func (r *Runner) stopDockerCompose(mt *managedTask, subcmd string) {
	mt.mu.Lock()
	if mt.cancel != nil {
		mt.cancel()
	}
	mt.mu.Unlock()

	r.stopDockerComposeLogFollow(mt)
	r.runDockerComposeCmd(mt, subcmd)
}

// startDockerComposeLogs spawns `docker compose logs -f --tail 50` and streams
// its output through the normal log channel. Called when compose up exits
// quickly because services are already running.
func (r *Runner) startDockerComposeLogs(mt *managedTask, parentCtx context.Context, env []string) {
	ctx, cancel := context.WithCancel(parentCtx)

	bin, baseArgs := resolveComposeCommand(mt)
	args := append(baseArgs, "logs", "-f", "--tail", "50")

	cmd := exec.Command(bin, args...)
	setProcGroup(cmd)
	cmd.Dir = mt.config.Cwd
	cmd.Env = env

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		r.emitLog(mt.config.Label, "stderr", fmt.Sprintf("[taskr] failed to start log follow: %v", err))
		cancel()
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		r.emitLog(mt.config.Label, "stderr", fmt.Sprintf("[taskr] failed to start log follow: %v", err))
		cancel()
		return
	}

	if err := cmd.Start(); err != nil {
		r.emitLog(mt.config.Label, "stderr", fmt.Sprintf("[taskr] failed to start log follow: %v", err))
		cancel()
		return
	}

	done := make(chan struct{})
	mt.mu.Lock()
	mt.logFollowCmd = cmd
	mt.logFollowCancel = cancel
	mt.logFollowDone = done
	mt.mu.Unlock()

	r.emitLog(mt.config.Label, "stdout", fmt.Sprintf("[taskr] following logs (pid %d)", cmd.Process.Pid))

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			r.emitLog(mt.config.Label, "stdout", scanner.Text())
		}
	}()
	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(stderr)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			r.emitLog(mt.config.Label, "stderr", scanner.Text())
		}
	}()

	go func() {
		wg.Wait()
		cmd.Wait()
		close(done)
		if ctx.Err() == nil {
			// Log follow exited on its own (services stopped externally?)
			r.emitLog(mt.config.Label, "stdout", "[taskr] log follow ended")
			mt.state.SetStatus(config.StatusStopped)
		}
	}()
}

// stopDockerComposeLogFollow kills any active docker compose log follow process.
func (r *Runner) stopDockerComposeLogFollow(mt *managedTask) {
	mt.mu.Lock()
	lfCmd := mt.logFollowCmd
	lfCancel := mt.logFollowCancel
	lfDone := mt.logFollowDone
	mt.logFollowCmd = nil
	mt.logFollowCancel = nil
	mt.logFollowDone = nil
	mt.mu.Unlock()

	if lfCancel != nil {
		lfCancel()
	}
	// The waiter goroutine in startDockerComposeLogs owns cmd.Wait() and closes
	// lfDone when it returns; wait on that rather than calling Wait() again
	// (concurrent Wait on the same process is unsafe).
	if lfCmd != nil && lfCmd.Process != nil && lfDone != nil {
		signalProcessGroup(lfCmd)
		select {
		case <-lfDone:
		case <-time.After(3 * time.Second):
			killProcessGroup(lfCmd)
			<-lfDone
		}
	}
}

// runDockerComposeCmd runs a docker compose subcommand (e.g. "stop", "down")
// synchronously in the task's working directory, streaming output to the log.
func (r *Runner) runDockerComposeCmd(mt *managedTask, subcmd string) {
	bin, baseArgs := resolveComposeCommand(mt)
	args := append(baseArgs, subcmd)

	r.emitLog(mt.config.Label, "stdout", fmt.Sprintf("[taskr] running docker compose %s...", subcmd))

	cmd := exec.Command(bin, args...)
	cmd.Dir = mt.config.Cwd

	// Build environment (same as the task)
	env := os.Environ()
	for k, v := range mt.config.Env {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}
	cmd.Env = env

	output, err := cmd.CombinedOutput()
	if len(output) > 0 {
		for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
			if line != "" {
				r.emitLog(mt.config.Label, "stdout", line)
			}
		}
	}
	if err != nil {
		r.emitLog(mt.config.Label, "stderr", fmt.Sprintf("[taskr] docker compose %s failed: %v", subcmd, err))
	} else {
		r.emitLog(mt.config.Label, "stdout", fmt.Sprintf("[taskr] docker compose %s completed", subcmd))
	}
}
