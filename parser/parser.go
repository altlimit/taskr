package parser

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/altlimit/taskr/config"
)

// --- Raw JSON schema types matching VSCode tasks.json ---

type rawTasksFile struct {
	Version string       `json:"version"`
	Tasks   []rawTask    `json:"tasks"`
	Options *rawOptions  `json:"options,omitempty"`
	Windows *rawPlatform `json:"windows,omitempty"`
	Linux   *rawPlatform `json:"linux,omitempty"`
	Osx     *rawPlatform `json:"osx,omitempty"`
}

type rawTask struct {
	Label          string             `json:"label"`
	Type           string             `json:"type"`
	Command        *rawCommandString  `json:"command,omitempty"`
	Args           []rawCommandString `json:"args,omitempty"`
	DependsOn      jsonStringOrArray  `json:"dependsOn,omitempty"`
	DependsOrder   string             `json:"dependsOrder,omitempty"`
	IsBackground   bool               `json:"isBackground,omitempty"`
	Group          json.RawMessage    `json:"group,omitempty"`
	Options        *rawOptions        `json:"options,omitempty"`
	ProblemMatcher json.RawMessage    `json:"problemMatcher,omitempty"`
	Windows        *rawPlatform       `json:"windows,omitempty"`
	Linux          *rawPlatform       `json:"linux,omitempty"`
	Osx            *rawPlatform       `json:"osx,omitempty"`
}

// rawPlatform holds the properties VS Code lets a "windows" / "linux" / "osx"
// block override, at task level or top level.
type rawPlatform struct {
	Command        *rawCommandString  `json:"command,omitempty"`
	Args           []rawCommandString `json:"args,omitempty"`
	Options        *rawOptions        `json:"options,omitempty"`
	ProblemMatcher json.RawMessage    `json:"problemMatcher,omitempty"`
}

type rawOptions struct {
	Cwd   string            `json:"cwd,omitempty"`
	Env   map[string]string `json:"env,omitempty"`
	Shell *rawShell         `json:"shell,omitempty"`
}

type rawShell struct {
	Executable string   `json:"executable,omitempty"`
	Args       []string `json:"args,omitempty"`
}

// rawCommandString is a command or arg: either a plain string or
// {"value": string | string[], "quoting": "escape" | "strong" | "weak"}.
type rawCommandString struct {
	Value   string
	Quoting string
}

func (c *rawCommandString) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*c = rawCommandString{Value: s}
		return nil
	}
	var obj struct {
		Value   json.RawMessage `json:"value"`
		Quoting string          `json:"quoting"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("command/arg must be a string or {value, quoting}: %w", err)
	}
	var v string
	if err := json.Unmarshal(obj.Value, &v); err != nil {
		// VS Code also allows an array of strings, joined with spaces.
		var parts []string
		if err := json.Unmarshal(obj.Value, &parts); err != nil {
			return fmt.Errorf("command/arg value must be a string or string array: %w", err)
		}
		v = strings.Join(parts, " ")
	}
	*c = rawCommandString{Value: v, Quoting: obj.Quoting}
	return nil
}

// currentOS selects which platform block ("windows", "linux", "osx") applies.
// A variable so tests can exercise other platforms.
var currentOS = runtime.GOOS

func (f *rawTasksFile) platform() *rawPlatform {
	return pickPlatform(f.Windows, f.Linux, f.Osx)
}

func (t *rawTask) platform() *rawPlatform {
	return pickPlatform(t.Windows, t.Linux, t.Osx)
}

func pickPlatform(windows, linux, osx *rawPlatform) *rawPlatform {
	switch currentOS {
	case "windows":
		return windows
	case "darwin":
		return osx
	default:
		return linux
	}
}

// mergeOptions layers override on top of base, the way VS Code merges a
// platform block's options over the general ones: cwd and shell replace,
// env merges key by key.
func mergeOptions(base, override *rawOptions) *rawOptions {
	if override == nil {
		return base
	}
	if base == nil {
		return override
	}
	merged := &rawOptions{Cwd: base.Cwd, Shell: base.Shell, Env: map[string]string{}}
	for k, v := range base.Env {
		merged.Env[k] = v
	}
	for k, v := range override.Env {
		merged.Env[k] = v
	}
	if override.Cwd != "" {
		merged.Cwd = override.Cwd
	}
	if override.Shell != nil {
		merged.Shell = override.Shell
	}
	return merged
}

// jsonStringOrArray handles dependsOn being either a string or []string.
type jsonStringOrArray []string

func (j *jsonStringOrArray) UnmarshalJSON(data []byte) error {
	// Try string first
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*j = []string{s}
		return nil
	}
	// Try array
	var arr []string
	if err := json.Unmarshal(data, &arr); err != nil {
		return err
	}
	*j = arr
	return nil
}

// FindTasksJSON walks up from startDir looking for .vscode/tasks.json.
// Returns the path and the workspace root directory.
func FindTasksJSON(startDir string) (tasksPath string, workspaceRoot string, err error) {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return "", "", err
	}

	for {
		candidate := filepath.Join(dir, ".vscode", "tasks.json")
		if _, err := os.Stat(candidate); err == nil {
			return candidate, dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", "", fmt.Errorf("could not find .vscode/tasks.json walking up from %s", startDir)
}

// FoundTasks represents a discovered tasks.json and its workspace root.
type FoundTasks struct {
	TasksPath     string
	WorkspaceRoot string
	RelPrefix     string // relative path prefix for labels (empty for root)
}

// FindAllTasksJSON finds all .vscode/tasks.json files recursively from rootDir.
// The root-level one (if it exists) has an empty RelPrefix; nested ones get a
// relative directory prefix for label disambiguation.
func FindAllTasksJSON(rootDir string) []FoundTasks {
	rootDir, _ = filepath.Abs(rootDir)
	var results []FoundTasks

	// Check root first
	rootTasksPath := filepath.Join(rootDir, ".vscode", "tasks.json")
	if _, err := os.Stat(rootTasksPath); err == nil {
		results = append(results, FoundTasks{
			TasksPath:     rootTasksPath,
			WorkspaceRoot: rootDir,
		})
	}

	// Walk subdirectories for nested tasks.json
	filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			// Skip hidden dirs EXCEPT .vscode (we need to enter it)
			if name != ".vscode" && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			if name == "node_modules" || name == "vendor" || name == "__pycache__" ||
				name == "dist" || name == "build" || name == "target" ||
				name == "bin" || name == "obj" {
				return filepath.SkipDir
			}
			return nil
		}
		// Check if this is tasks.json inside a .vscode directory
		if d.Name() == "tasks.json" && filepath.Base(filepath.Dir(path)) == ".vscode" {
			absPath, _ := filepath.Abs(path)
			if absPath == rootTasksPath {
				return nil // already added as root
			}
			wsRoot := filepath.Dir(filepath.Dir(path)) // parent of .vscode
			rel, _ := filepath.Rel(rootDir, wsRoot)
			results = append(results, FoundTasks{
				TasksPath:     path,
				WorkspaceRoot: wsRoot,
				RelPrefix:     filepath.ToSlash(rel),
			})
		}
		return nil
	})

	return results
}

// PrefixTasks adds a directory prefix to all task labels and their dependsOn
// references, for disambiguation when merging tasks from multiple tasks.json files.
func PrefixTasks(tasks []config.TaskConfig, prefix string) {
	if prefix == "" {
		return
	}
	for i := range tasks {
		tasks[i].Label = prefix + "/" + tasks[i].Label
		for j := range tasks[i].DependsOn {
			tasks[i].DependsOn[j] = prefix + "/" + tasks[i].DependsOn[j]
		}
	}
}

// stripComments removes single-line // comments and trailing commas from
// JSON-with-comments (JSONC) content used by VSCode.
func stripComments(data []byte) []byte {
	lines := strings.Split(string(data), "\n")
	var result []string
	inBlockComment := false
	for _, line := range lines {
		if inBlockComment {
			if idx := strings.Index(line, "*/"); idx >= 0 {
				line = line[idx+2:]
				inBlockComment = false
			} else {
				continue
			}
		}
		// Remove block comment starts
		if idx := strings.Index(line, "/*"); idx >= 0 {
			endIdx := strings.Index(line[idx+2:], "*/")
			if endIdx >= 0 {
				line = line[:idx] + line[idx+2+endIdx+2:]
			} else {
				line = line[:idx]
				inBlockComment = true
			}
		}
		// Remove line comments (// but not inside strings - simple heuristic)
		if idx := lineCommentIndex(line); idx >= 0 {
			line = line[:idx]
		}
		result = append(result, line)
	}
	joined := strings.Join(result, "\n")
	// Remove trailing commas before } or ]
	re := regexp.MustCompile(`,\s*([}\]])`)
	joined = re.ReplaceAllString(joined, "$1")
	return []byte(joined)
}

// lineCommentIndex finds the index of a // line comment that is NOT inside a quoted string.
func lineCommentIndex(line string) int {
	inString := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && inString {
			escaped = true
			continue
		}
		if ch == '"' {
			inString = !inString
			continue
		}
		if !inString && i+1 < len(line) && ch == '/' && line[i+1] == '/' {
			return i
		}
	}
	return -1
}

var varRe = regexp.MustCompile(`\$\{([^}]+)\}`)

// resolveVariables replaces VSCode-style variables in a string.
func resolveVariables(s string, workspaceRoot string) string {
	return varRe.ReplaceAllStringFunc(s, func(match string) string {
		inner := match[2 : len(match)-1] // strip ${ and }
		switch {
		case inner == "workspaceFolder":
			return workspaceRoot
		case inner == "workspaceRoot":
			return workspaceRoot
		case inner == "cwd":
			cwd, _ := os.Getwd()
			return cwd
		case strings.HasPrefix(inner, "env:"):
			envVar := inner[4:]
			return os.Getenv(envVar)
		case inner == "pathSeparator":
			return string(os.PathSeparator)
		default:
			return match // leave unresolved
		}
	})
}

// Parse reads a tasks.json file and returns resolved TaskConfigs.
func Parse(tasksPath string, workspaceRoot string) ([]config.TaskConfig, error) {
	data, err := os.ReadFile(tasksPath)
	if err != nil {
		return nil, fmt.Errorf("reading tasks.json: %w", err)
	}

	data = stripComments(data)

	var raw rawTasksFile
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing tasks.json: %w", err)
	}

	// Global env/cwd/shell from top-level options, with the top-level
	// platform block ("windows": {"options": ...}) layered on top.
	globalOpts := raw.Options
	if p := raw.platform(); p != nil {
		globalOpts = mergeOptions(globalOpts, p.Options)
	}
	globalEnv := map[string]string{}
	globalCwd := ""
	var globalShell *rawShell
	if globalOpts != nil {
		for k, v := range globalOpts.Env {
			globalEnv[k] = resolveVariables(v, workspaceRoot)
		}
		if globalOpts.Cwd != "" {
			globalCwd = resolveVariables(globalOpts.Cwd, workspaceRoot)
		}
		globalShell = globalOpts.Shell
	}

	var configs []config.TaskConfig

	for _, rt := range raw.Tasks {
		// Apply the task's platform block for this OS: command, args and
		// problemMatcher replace; options merge.
		if p := rt.platform(); p != nil {
			if p.Command != nil {
				rt.Command = p.Command
			}
			if p.Args != nil {
				rt.Args = p.Args
			}
			if p.ProblemMatcher != nil {
				rt.ProblemMatcher = p.ProblemMatcher
			}
			rt.Options = mergeOptions(rt.Options, p.Options)
		}

		tc := config.TaskConfig{
			Label:        rt.Label,
			Type:         rt.Type,
			Args:         make([]string, len(rt.Args)),
			DependsOn:    []string(rt.DependsOn),
			DependsOrder: rt.DependsOrder,
			IsBackground: rt.IsBackground,
		}
		if rt.Command != nil {
			tc.Command = resolveVariables(rt.Command.Value, workspaceRoot)
			tc.CommandQuoting = rt.Command.Quoting
		}

		if tc.DependsOrder == "" {
			tc.DependsOrder = "parallel"
		}
		if tc.Type == "" {
			tc.Type = "shell"
		}

		// Resolve args
		for i, a := range rt.Args {
			tc.Args[i] = resolveVariables(a.Value, workspaceRoot)
			if a.Quoting != "" {
				if tc.ArgQuoting == nil {
					tc.ArgQuoting = make([]string, len(rt.Args))
				}
				tc.ArgQuoting[i] = a.Quoting
			}
		}

		// Resolve shell: task options.shell wins over the global one.
		shell := globalShell
		if rt.Options != nil && rt.Options.Shell != nil {
			shell = rt.Options.Shell
		}
		if shell != nil {
			tc.Shell.Executable = resolveVariables(shell.Executable, workspaceRoot)
			if shell.Args != nil {
				tc.Shell.Args = make([]string, len(shell.Args))
				for i, a := range shell.Args {
					tc.Shell.Args[i] = resolveVariables(a, workspaceRoot)
				}
			}
		}

		if tc.IsBackground {
			tc.EndsPattern = endsPatternFrom(rt.ProblemMatcher)
		}

		// Resolve group
		if rt.Group != nil {
			var groupStr string
			if err := json.Unmarshal(rt.Group, &groupStr); err == nil {
				tc.Group = groupStr
			} else {
				var groupObj struct {
					Kind string `json:"kind"`
				}
				if err := json.Unmarshal(rt.Group, &groupObj); err == nil {
					tc.Group = groupObj.Kind
				}
			}
		}

		// Merge env: OS env is handled at exec time, here we layer global + task
		mergedEnv := map[string]string{}
		for k, v := range globalEnv {
			mergedEnv[k] = v
		}
		if rt.Options != nil {
			for k, v := range rt.Options.Env {
				mergedEnv[k] = resolveVariables(v, workspaceRoot)
			}
		}
		tc.Env = mergedEnv

		// Resolve cwd
		cwd := globalCwd
		if rt.Options != nil && rt.Options.Cwd != "" {
			cwd = resolveVariables(rt.Options.Cwd, workspaceRoot)
		}
		if cwd == "" {
			cwd = workspaceRoot
		}
		if !filepath.IsAbs(cwd) {
			cwd = filepath.Join(workspaceRoot, cwd)
		}
		tc.Cwd = cwd

		// Extract TASKR_* overrides from env
		parseTaskrEnvOverrides(&tc)
		detectDockerCompose(&tc)

		configs = append(configs, tc)
	}

	return configs, nil
}

// parseTaskrEnvOverrides reads TASKR_* env vars from the task's merged env
// and applies them as watch config. These don't cause VSCode lint errors
// because env vars in tasks.json are freeform.
func parseTaskrEnvOverrides(tc *config.TaskConfig) {
	if v, ok := tc.Env["TASKR_WATCH"]; ok {
		switch strings.ToLower(v) {
		case "true", "1", "yes":
			tc.WatchMode = config.WatchSelf
			tc.WatchEnabled = true
		case "false", "0", "no":
			tc.WatchMode = config.WatchNone
			tc.WatchEnabled = false
		}
		delete(tc.Env, "TASKR_WATCH") // don't pass to child process
	}

	if v, ok := tc.Env["TASKR_WATCH_EXTENSIONS"]; ok {
		parts := strings.Split(v, ",")
		for _, ext := range parts {
			ext = strings.TrimSpace(ext)
			if ext != "" {
				if !strings.HasPrefix(ext, ".") {
					ext = "." + ext
				}
				tc.WatchExtensions = append(tc.WatchExtensions, ext)
			}
		}
		delete(tc.Env, "TASKR_WATCH_EXTENSIONS")
	}

	if v, ok := tc.Env["TASKR_WATCH_PATHS"]; ok {
		parts := strings.Split(v, ",")
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				tc.WatchPaths = append(tc.WatchPaths, p)
			}
		}
		delete(tc.Env, "TASKR_WATCH_PATHS")
	}

	if v, ok := tc.Env["TASKR_HIDE"]; ok {
		switch strings.ToLower(v) {
		case "true", "1", "yes":
			tc.HideLogs = true
		case "false", "0", "no":
			tc.HideLogs = false
		}
		delete(tc.Env, "TASKR_HIDE")
	}
}

// dockerComposePattern matches docker compose up, docker-compose up, and
// podman-compose up commands.
var dockerComposePattern = regexp.MustCompile(`(?i)\b(?:docker[- ]compose|podman-compose)\s+up\b`)

// detectDockerCompose checks if the task command is a docker compose up variant
// and sets the DockerCompose flag accordingly.
func detectDockerCompose(tc *config.TaskConfig) {
	fullCmd := tc.Command
	if len(tc.Args) > 0 {
		fullCmd += " " + strings.Join(tc.Args, " ")
	}
	if dockerComposePattern.MatchString(fullCmd) {
		tc.DockerCompose = true
	}
}

// ResolveDependencies takes a selected task label, the full list of configs,
// and returns the flat list of tasks to run (resolving dependsOn recursively).
// Returns tasks in dependency order.
func ResolveDependencies(label string, allTasks []config.TaskConfig) ([]config.TaskConfig, error) {
	return ResolveMultipleDependencies([]string{label}, allTasks)
}

// ResolveMultipleDependencies takes multiple selected task labels, resolves all
// their dependsOn chains, and returns a merged, deduplicated list in dependency
// order. Compound tasks (dependsOn but no command) are kept: the runner needs
// them to honour their dependsOrder and to gate tasks that depend on them.
// A dependency cycle is an error, as it is in VS Code.
func ResolveMultipleDependencies(labels []string, allTasks []config.TaskConfig) ([]config.TaskConfig, error) {
	taskMap := map[string]config.TaskConfig{}
	for _, t := range allTasks {
		taskMap[t.Label] = t
	}

	const (
		unvisited = iota
		visiting
		done
	)
	state := map[string]int{}
	var path []string
	var result []config.TaskConfig

	var resolve func(l string) error
	resolve = func(l string) error {
		switch state[l] {
		case done:
			return nil
		case visiting:
			cycle := append([]string{}, path...)
			for i, p := range cycle {
				if p == l {
					cycle = cycle[i:]
					break
				}
			}
			cycle = append(cycle, l)
			return fmt.Errorf("dependency cycle: %s", strings.Join(cycle, " -> "))
		}

		t, ok := taskMap[l]
		if !ok {
			if len(path) > 0 {
				return fmt.Errorf("task %q (dependency of %q) not found", l, path[len(path)-1])
			}
			return fmt.Errorf("task %q not found", l)
		}

		state[l] = visiting
		path = append(path, l)
		for _, dep := range t.DependsOn {
			if err := resolve(dep); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		state[l] = done

		result = append(result, t)
		return nil
	}

	for _, label := range labels {
		if err := resolve(label); err != nil {
			return nil, err
		}
	}

	return result, nil
}
