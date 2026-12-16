package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"sync/atomic"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/altlimit/taskr/config"
	"github.com/altlimit/taskr/parser"
	"github.com/altlimit/taskr/runner"
	"github.com/altlimit/taskr/tui"
	"github.com/altlimit/taskr/watcher"
)

var version = "dev"

// tuiProgram is set once the Bubble Tea program is running so that background
// goroutines (e.g. config watcher) can safely call p.Send.
var tuiProgram atomic.Pointer[tea.Program]

func main() {
	showVersion := flag.Bool("v", false, "Show version")
	configPath := flag.String("config", "", "Path to tasks.json (default: auto-detect .vscode/tasks.json)")
	noWatch := flag.Bool("no-watch", false, "Disable file watching for all tasks")
	debounce := flag.Duration("watch-debounce", 300*time.Millisecond, "File watcher debounce duration")
	flag.Parse()

	if *showVersion {
		fmt.Println("taskr version", version)
		os.Exit(0)
	}

	taskLabels := flag.Args() // Support multiple labels: taskr api web worker

	// 1. Find and parse tasks.json (supports nested .vscode/tasks.json)
	var workspaceRoot string
	var allTasks []config.TaskConfig
	var allFoundFiles []parser.FoundTasks
	var err error

	if *configPath != "" {
		// Explicit --config: use only that one file
		workspaceRoot, _ = os.Getwd()
		tasks, parseErr := parser.Parse(*configPath, workspaceRoot)
		if parseErr != nil {
			log.Fatalf("Error parsing tasks.json: %v", parseErr)
		}
		allTasks = tasks
		allFoundFiles = []parser.FoundTasks{{
			TasksPath:     *configPath,
			WorkspaceRoot: workspaceRoot,
		}}
	} else {
		cwd, _ := os.Getwd()
		_, workspaceRoot, err = parser.FindTasksJSON(cwd)
		if err != nil {
			// No tasks.json found walking up — use cwd as workspace root
			// and rely on recursive discovery in subdirectories.
			workspaceRoot = cwd
		}

		// Discover all .vscode/tasks.json recursively
		allFoundFiles = parser.FindAllTasksJSON(workspaceRoot)
		if len(allFoundFiles) == 0 {
			log.Fatal("No .vscode/tasks.json found in workspace or subdirectories")
		}

		for _, found := range allFoundFiles {
			tasks, parseErr := parser.Parse(found.TasksPath, found.WorkspaceRoot)
			if parseErr != nil {
				fmt.Fprintf(os.Stderr, "[taskr] warning: could not parse %s: %v\n", found.TasksPath, parseErr)
				continue
			}
			parser.PrefixTasks(tasks, found.RelPrefix)
			allTasks = append(allTasks, tasks...)
		}
	}

	if len(allTasks) == 0 {
		log.Fatal("No tasks found in tasks.json")
	}

	// 2. If no task labels given, show interactive picker (multi-select)
	if len(taskLabels) == 0 {
		taskLabels, err = pickTasks(allTasks)
		if err != nil {
			log.Fatalf("Error: %v", err)
		}
		if len(taskLabels) == 0 {
			log.Fatal("No tasks selected")
		}
	}

	// 3. Resolve dependencies for all selected labels (merged, deduped)
	tasksToRun, err := parser.ResolveMultipleDependencies(taskLabels, allTasks)
	if err != nil {
		log.Fatalf("Error resolving tasks: %v", err)
	}

	// 4. Detect watch modes
	for i := range tasksToRun {
		if *noWatch {
			tasksToRun[i].WatchMode = config.WatchNone
			tasksToRun[i].WatchEnabled = false
		} else {
			watcher.DetectWatchMode(&tasksToRun[i])
		}
	}

	// 5. Start the runner
	r := runner.New(tasksToRun)
	r.StartAll()

	// 6. Start file watchers (in background so TUI starts immediately)
	w := watcher.New(*debounce)
	go func() {
		for _, tc := range tasksToRun {
			if tc.IsCompound() {
				continue // runs nothing, so nothing to restart
			}
			if err := w.Watch(tc, workspaceRoot, func(label string) {
				r.RestartTask(label)
				if p := tuiProgram.Load(); p != nil {
					p.Send(tui.ClearURLsMsg{Label: label})
				}
			}); err != nil {
				fmt.Fprintf(os.Stderr, "[taskr] warning: could not watch files for %s: %v\n", tc.Label, err)
			}
		}
	}()

	// Watch all discovered tasks.json files — reload everything when any changes.
	reloadAllConfigs := func() {
		var newAllTasks []config.TaskConfig
		currentFiles := allFoundFiles
		if *configPath == "" {
			// Re-discover in case new projects were added/removed
			currentFiles = parser.FindAllTasksJSON(workspaceRoot)
		}
		for _, found := range currentFiles {
			tasks, parseErr := parser.Parse(found.TasksPath, found.WorkspaceRoot)
			if parseErr != nil {
				fmt.Fprintf(os.Stderr, "[taskr] warning: tasks.json reload failed for %s: %v\n", found.TasksPath, parseErr)
				continue
			}
			parser.PrefixTasks(tasks, found.RelPrefix)
			newAllTasks = append(newAllTasks, tasks...)
		}

		// Re-resolve each originally-selected label
		seen := map[string]bool{}
		var newTasks []config.TaskConfig
		for _, l := range taskLabels {
			resolved, resolveErr := parser.ResolveDependencies(l, newAllTasks)
			if resolveErr != nil {
				r.Log("taskr", fmt.Sprintf("[taskr] warning: skipping %q after config reload: %v", l, resolveErr))
				continue
			}
			for _, t := range resolved {
				if !seen[t.Label] {
					seen[t.Label] = true
					if *noWatch {
						t.WatchMode = config.WatchNone
						t.WatchEnabled = false
					} else {
						watcher.DetectWatchMode(&t)
					}
					newTasks = append(newTasks, t)
				}
			}
		}
		r.Reload(newTasks)
		if p := tuiProgram.Load(); p != nil {
			p.Send(tui.ReloadMsg{Labels: r.TaskOrder()})
		}
	}

	for _, found := range allFoundFiles {
		fp := found.TasksPath
		if err := w.WatchConfig(fp, reloadAllConfigs); err != nil {
			fmt.Fprintf(os.Stderr, "[taskr] warning: could not watch %s: %v\n", fp, err)
		}
	}

	// 7. Launch TUI
	model := tui.NewModel(r,
		func(label string) bool { return w.Toggle(label) },
		func(label string) bool { return w.IsEnabled(label) },
	)
	p := tea.NewProgram(model, tea.WithAltScreen(), tea.WithMouseCellMotion())
	tuiProgram.Store(p)

	if _, err := p.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "TUI error: %v\n", err)
	}

	// 8. Cleanup
	w.Shutdown()
	r.Shutdown()
}

// pickTasks shows an interactive task picker.
// Space toggles tasks, Enter confirms. If nothing is toggled, runs the highlighted task.
func pickTasks(tasks []config.TaskConfig) ([]string, error) {
	m := pickerModel{tasks: tasks, toggled: make(map[int]bool)}
	p := tea.NewProgram(m)
	result, err := p.Run()
	if err != nil {
		return nil, err
	}
	pm := result.(pickerModel)
	if pm.cancelled {
		return nil, fmt.Errorf("cancelled")
	}
	return pm.selected(), nil
}

type pickerModel struct {
	tasks     []config.TaskConfig
	cursor    int
	toggled   map[int]bool
	cancelled bool
	done      bool
}

func (m pickerModel) Init() tea.Cmd { return nil }

func (m pickerModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.String() {
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
			}
		case "down", "j":
			if m.cursor < len(m.tasks)-1 {
				m.cursor++
			}
		case " ":
			m.toggled[m.cursor] = !m.toggled[m.cursor]
		case "enter":
			m.done = true
			return m, tea.Quit
		case "q", "ctrl+c", "esc":
			m.cancelled = true
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m pickerModel) View() string {
	s := "\n  \033[1;35m❯ TaskR\033[0m  \033[2mSelect tasks (Space toggle, Enter confirm)\033[0m\n\n"
	for i, t := range m.tasks {
		cursor := "  "
		if m.cursor == i {
			cursor = "\033[35m❯ \033[0m"
		}
		check := "\033[2m○\033[0m"
		if m.toggled[i] {
			check = "\033[32m✓\033[0m"
		}
		desc := t.Command
		if len(t.DependsOn) > 0 {
			desc = fmt.Sprintf("(%d tasks) %s", len(t.DependsOn), desc)
		}
		label := t.Label
		if m.cursor == i {
			label = "\033[1m" + label + "\033[0m"
		}
		s += fmt.Sprintf("%s%s %s  \033[2m%s\033[0m\n", cursor, check, label, desc)
	}
	s += "\n"
	return s
}

func (m pickerModel) selected() []string {
	var labels []string
	for i, t := range m.tasks {
		if m.toggled[i] {
			labels = append(labels, t.Label)
		}
	}
	// If nothing toggled, use the highlighted task
	if len(labels) == 0 && len(m.tasks) > 0 {
		labels = []string{m.tasks[m.cursor].Label}
	}
	return labels
}
