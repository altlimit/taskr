package config

import (
	"sync"
	"time"
)

// WatchMode determines how file watching behaves for a task.
type WatchMode string

const (
	WatchNone    WatchMode = "none"    // No file watching
	WatchSelf    WatchMode = "self"    // We watch & restart the process
	WatchBuiltin WatchMode = "builtin" // Command has its own watcher (e.g. vite, nodemon)
)

// TaskStatus represents the current state of a running task.
type TaskStatus int

const (
	StatusPending TaskStatus = iota
	StatusRunning
	StatusStopped
	StatusRestarting
	StatusErrored
	StatusBlocked // waiting on a dependency that failed
)

func (s TaskStatus) String() string {
	switch s {
	case StatusPending:
		return "pending"
	case StatusRunning:
		return "running"
	case StatusStopped:
		return "stopped"
	case StatusRestarting:
		return "restarting"
	case StatusErrored:
		return "errored"
	case StatusBlocked:
		return "blocked"
	default:
		return "unknown"
	}
}

// TaskConfig is the resolved configuration for a single runnable task.
type TaskConfig struct {
	Label        string
	Type         string // "shell" or "process"
	Command      string
	Args         []string
	Cwd          string
	Env          map[string]string
	DependsOn    []string
	DependsOrder string // "parallel" or "sequence"
	IsBackground bool
	Group        string

	// Quoting requested via VS Code's {"value", "quoting"} form for the
	// command / each arg: "escape", "strong", "weak", or "" for the default.
	CommandQuoting string
	ArgQuoting     []string // nil, or same length as Args

	// Shell is the task's options.shell (after task/global/platform merging).
	// Empty Executable means "use the platform default shell".
	Shell ShellConfig

	// EndsPattern is the background problem matcher's endsPattern. A
	// background task counts as ready for its dependents once a line of its
	// output matches; with no pattern it is ready as soon as it starts.
	EndsPattern string

	// Watch settings
	WatchMode       WatchMode
	WatchEnabled    bool     // Runtime toggle (can be flipped in TUI)
	WatchExtensions []string // e.g. [".go", ".html", ".tmpl"]
	WatchPaths      []string // relative paths to watch (default: workspace root)

	// Docker compose
	DockerCompose bool // Task is a docker compose up command

	// Display settings
	HideLogs bool // Hide log output in TUI (task still runs)
}

// ShellConfig mirrors VS Code's options.shell.
type ShellConfig struct {
	Executable string
	// Args is nil when not given. When Executable is also given, Args
	// replaces the default shell args (e.g. -c, -Command, /d /c);
	// otherwise the defaults are appended after Args.
	Args []string
}

// IsCompound reports whether the task only groups its dependsOn tasks and
// has no command of its own.
func (t TaskConfig) IsCompound() bool {
	return t.Command == "" && len(t.DependsOn) > 0
}

// LogLine is a single log entry emitted by a running task.
type LogLine struct {
	TaskLabel string
	Content   string
	Stream    string // "stdout" or "stderr"
	Timestamp time.Time
}

// TaskState holds the runtime state for a single managed task.
type TaskState struct {
	Config TaskConfig
	Status TaskStatus
	mu     sync.Mutex
}

func (ts *TaskState) SetStatus(s TaskStatus) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.Status = s
}

func (ts *TaskState) GetStatus() TaskStatus {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.Status
}
