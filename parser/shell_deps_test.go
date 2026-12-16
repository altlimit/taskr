package parser

import (
	"reflect"
	"strings"
	"testing"

	"github.com/altlimit/taskr/config"
)

func withOS(t *testing.T, goos string) {
	t.Helper()
	prev := currentOS
	currentOS = goos
	t.Cleanup(func() { currentOS = prev })
}

func parseOne(t *testing.T, content, label string) config.TaskConfig {
	t.Helper()
	tasksPath, wsRoot := writeTempTasksJSON(t, content)
	configs, err := Parse(tasksPath, wsRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range configs {
		if c.Label == label {
			return c
		}
	}
	t.Fatalf("task %q not found", label)
	return config.TaskConfig{}
}

func TestParse_ShellOptions(t *testing.T) {
	content := `{
		"version": "2.0.0",
		"options": { "shell": { "executable": "bash", "args": ["-lc"] } },
		"tasks": [
			{ "label": "global", "command": "make" },
			{ "label": "own", "command": "dir",
			  "options": { "shell": { "executable": "cmd.exe", "args": ["/d", "/c"] } } },
			{ "label": "exeOnly", "command": "x",
			  "options": { "shell": { "executable": "pwsh" } } }
		]
	}`
	if got := parseOne(t, content, "global").Shell; !reflect.DeepEqual(got, config.ShellConfig{Executable: "bash", Args: []string{"-lc"}}) {
		t.Errorf("global shell = %+v", got)
	}
	if got := parseOne(t, content, "own").Shell; !reflect.DeepEqual(got, config.ShellConfig{Executable: "cmd.exe", Args: []string{"/d", "/c"}}) {
		t.Errorf("task shell = %+v", got)
	}
	if got := parseOne(t, content, "exeOnly").Shell; got.Executable != "pwsh" || got.Args != nil {
		t.Errorf("executable-only shell = %+v, want args nil", got)
	}
}

func TestParse_PlatformOverrides(t *testing.T) {
	content := `{
		"version": "2.0.0",
		"options": { "env": { "A": "1" } },
		"windows": { "options": { "shell": { "executable": "cmd.exe" }, "env": { "B": "win" } } },
		"tasks": [
			{
				"label": "build",
				"command": "./build.sh",
				"args": ["--release"],
				"options": { "env": { "C": "3" } },
				"windows": {
					"command": "build.cmd",
					"options": { "env": { "C": "win" } }
				},
				"osx": { "command": "./build-mac.sh" }
			}
		]
	}`

	withOS(t, "windows")
	win := parseOne(t, content, "build")
	if win.Command != "build.cmd" {
		t.Errorf("windows command = %q", win.Command)
	}
	if !reflect.DeepEqual(win.Args, []string{"--release"}) {
		t.Errorf("windows args = %v (should keep the general args)", win.Args)
	}
	if win.Shell.Executable != "cmd.exe" {
		t.Errorf("windows shell = %+v (from top-level windows block)", win.Shell)
	}
	if win.Env["A"] != "1" || win.Env["B"] != "win" || win.Env["C"] != "win" {
		t.Errorf("windows env = %v", win.Env)
	}

	withOS(t, "darwin")
	if mac := parseOne(t, content, "build"); mac.Command != "./build-mac.sh" || mac.Shell.Executable != "" {
		t.Errorf("osx task = %q shell %+v", mac.Command, mac.Shell)
	}

	withOS(t, "linux")
	if lin := parseOne(t, content, "build"); lin.Command != "./build.sh" || lin.Env["C"] != "3" {
		t.Errorf("linux task = %q env %v", lin.Command, lin.Env)
	}
}

func TestParse_QuotedArgs(t *testing.T) {
	content := `{
		"version": "2.0.0",
		"tasks": [{
			"label": "t",
			"command": { "value": "${workspaceFolder}/my tool", "quoting": "strong" },
			"args": ["plain", { "value": "$HOME", "quoting": "weak" }, { "value": ["a", "b"], "quoting": "escape" }]
		}]
	}`
	tasksPath, wsRoot := writeTempTasksJSON(t, content)
	configs, err := Parse(tasksPath, wsRoot)
	if err != nil {
		t.Fatal(err)
	}
	tc := configs[0]
	if tc.Command != wsRoot+"/my tool" || tc.CommandQuoting != "strong" {
		t.Errorf("command = %q quoting %q", tc.Command, tc.CommandQuoting)
	}
	if !reflect.DeepEqual(tc.Args, []string{"plain", "$HOME", "a b"}) {
		t.Errorf("args = %v", tc.Args)
	}
	if !reflect.DeepEqual(tc.ArgQuoting, []string{"", "weak", "escape"}) {
		t.Errorf("arg quoting = %v", tc.ArgQuoting)
	}
}

func TestParse_BackgroundEndsPattern(t *testing.T) {
	content := `{
		"version": "2.0.0",
		"tasks": [
			{ "label": "str", "command": "x", "isBackground": true,
			  "problemMatcher": { "pattern": { "regexp": "^x$" },
			    "background": { "activeOnStart": true, "beginsPattern": "^start", "endsPattern": "^Server ready" } } },
			{ "label": "obj", "command": "x", "isBackground": true,
			  "problemMatcher": [ "$eslint-stylish",
			    { "background": { "endsPattern": { "regexp": "listening on \\d+" } } } ] },
			{ "label": "tsc", "command": "tsc -w", "isBackground": true, "problemMatcher": "$tsc-watch" },
			{ "label": "base", "command": "tsc -w", "isBackground": true,
			  "problemMatcher": { "base": "$tsc-watch", "owner": "mine" } },
			{ "label": "none", "command": "x", "isBackground": true, "problemMatcher": [] },
			{ "label": "notBg", "command": "x",
			  "problemMatcher": { "background": { "endsPattern": "ignored" } } }
		]
	}`
	want := map[string]string{
		"str":   "^Server ready",
		"obj":   `listening on \d+`,
		"tsc":   knownBackgroundEndsPatterns["$tsc-watch"],
		"base":  knownBackgroundEndsPatterns["$tsc-watch"],
		"none":  "",
		"notBg": "",
	}
	for label, w := range want {
		if got := parseOne(t, content, label).EndsPattern; got != w {
			t.Errorf("%s: endsPattern = %q, want %q", label, got, w)
		}
	}
}

func TestResolveDependencies_Cycle(t *testing.T) {
	tasks := []config.TaskConfig{
		{Label: "a", Command: "echo a", DependsOn: []string{"b"}},
		{Label: "b", Command: "echo b", DependsOn: []string{"c"}},
		{Label: "c", Command: "echo c", DependsOn: []string{"a"}},
	}
	_, err := ResolveDependencies("a", tasks)
	if err == nil || !strings.Contains(err.Error(), "a -> b -> c -> a") {
		t.Errorf("expected cycle error, got %v", err)
	}
}

func TestResolveDependencies_SequenceCompoundKept(t *testing.T) {
	tasks := []config.TaskConfig{
		{Label: "build", Command: "make"},
		{Label: "agents", Command: "run-agents", DependsOn: []string{"build"}},
		{Label: "stack", DependsOn: []string{"agents"}, DependsOrder: "sequence"},
	}
	result, err := ResolveDependencies("stack", tasks)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(labelList(result), ","); got != "build,agents,stack" {
		t.Errorf("got %s", got)
	}
}
