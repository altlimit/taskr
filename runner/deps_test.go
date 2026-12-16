//go:build !windows

package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/altlimit/taskr/config"
)

// shTask is a shell task run by /bin/sh in dir.
func shTask(label, command, dir string) config.TaskConfig {
	return config.TaskConfig{
		Label:        label,
		Type:         "shell",
		Command:      command,
		Cwd:          dir,
		DependsOrder: "parallel",
		Shell:        config.ShellConfig{Executable: "/bin/sh"},
	}
}

func startRunner(t *testing.T, tasks ...config.TaskConfig) *Runner {
	t.Helper()
	r := New(tasks)
	go func() {
		for range r.LogCh() {
		}
	}()
	go func() {
		for range r.URLCh() {
		}
	}()
	r.StartAll()
	t.Cleanup(r.Shutdown)
	return r
}

// events reads the lines tasks appended to the events file.
func events(dir string) []string {
	data, _ := os.ReadFile(filepath.Join(dir, "events"))
	return strings.Fields(string(data))
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func eventsEqual(dir string, want ...string) func() bool {
	return func() bool { return strings.Join(events(dir), " ") == strings.Join(want, " ") }
}

func TestDeps_DependentWaitsForDependency(t *testing.T) {
	dir := t.TempDir()
	build := shTask("build", "sleep 0.3; echo build >> events", dir)
	app := shTask("app", "echo app >> events", dir)
	app.DependsOn = []string{"build"}

	startRunner(t, build, app)
	waitUntil(t, "build then app", eventsEqual(dir, "build", "app"))
}

func TestDeps_ParallelDependenciesRunTogether(t *testing.T) {
	dir := t.TempDir()
	// Each of a and b waits for the other's marker, so they only finish if
	// they run at the same time.
	a := shTask("a", "touch a.started; while [ ! -f b.started ]; do sleep 0.05; done; echo a >> events", dir)
	b := shTask("b", "touch b.started; while [ ! -f a.started ]; do sleep 0.05; done; echo b >> events", dir)
	all := config.TaskConfig{Label: "all", DependsOn: []string{"a", "b"}, DependsOrder: "parallel"}
	after := shTask("after", "echo after >> events", dir)
	after.DependsOn = []string{"all"}

	startRunner(t, a, b, all, after)
	waitUntil(t, "a and b, then after", func() bool {
		ev := events(dir)
		return len(ev) == 3 && ev[2] == "after"
	})
}

func TestDeps_SequenceRunsOneAfterAnother(t *testing.T) {
	dir := t.TempDir()
	first := shTask("first", "sleep 0.3; echo first >> events", dir)
	second := shTask("second", "echo second >> events", dir)
	third := shTask("third", "echo third >> events", dir)
	stack := config.TaskConfig{Label: "stack", DependsOn: []string{"first", "second", "third"}, DependsOrder: "sequence"}

	r := startRunner(t, first, second, third, stack)
	// A restart (e.g. from the file watcher) must not start "third" early.
	time.Sleep(50 * time.Millisecond)
	r.RestartTask("third")
	waitUntil(t, "sequence order", eventsEqual(dir, "first", "second", "third"))

	for _, l := range r.TaskOrder() {
		if l == "stack" {
			t.Error("compound task should not be listed in TaskOrder")
		}
	}
}

func TestDeps_FailedDependencyBlocksUntilItSucceeds(t *testing.T) {
	dir := t.TempDir()
	build := shTask("build", "test -f fixed || exit 1; echo build >> events", dir)
	app := shTask("app", "echo app >> events", dir)
	app.DependsOn = []string{"build"}

	r := startRunner(t, build, app)
	waitUntil(t, "app blocked", func() bool { return r.GetStatus("app") == config.StatusBlocked })
	time.Sleep(200 * time.Millisecond)
	if ev := events(dir); len(ev) != 0 {
		t.Fatalf("app ran although build failed: %v", ev)
	}

	// Restarting app by hand must not bypass the failed dependency.
	r.RestartTask("app")
	time.Sleep(200 * time.Millisecond)
	if ev := events(dir); len(ev) != 0 {
		t.Fatalf("restart bypassed the failed dependency: %v", ev)
	}

	// Fix the build and restart it: app follows.
	if err := os.WriteFile(filepath.Join(dir, "fixed"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r.RestartTask("build")
	waitUntil(t, "build then app after fix", eventsEqual(dir, "build", "app"))
}

func TestDeps_BackgroundReadyOnEndsPattern(t *testing.T) {
	dir := t.TempDir()
	server := shTask("server", "echo booting; sleep 0.3; echo ready >> events; printf '\\033[32mServer READY\\033[0m\\n'; sleep 30", dir)
	server.IsBackground = true
	server.EndsPattern = `^Server READY$` // must match with ANSI colors stripped
	client := shTask("client", "echo client >> events", dir)
	client.DependsOn = []string{"server"}

	startRunner(t, server, client)
	waitUntil(t, "server ready then client", eventsEqual(dir, "ready", "client"))
}

func TestDeps_BackgroundWithoutMatcherReadyOnStart(t *testing.T) {
	dir := t.TempDir()
	server := shTask("server", "sleep 30", dir)
	server.IsBackground = true
	client := shTask("client", "echo client >> events", dir)
	client.DependsOn = []string{"server"}

	startRunner(t, server, client)
	waitUntil(t, "client starts while server runs", eventsEqual(dir, "client"))
}

func TestDeps_SharedDependencyRunsOnce(t *testing.T) {
	dir := t.TempDir()
	base := shTask("base", "echo base >> events", dir)
	a := shTask("a", "echo a >> events", dir)
	a.DependsOn = []string{"base"}
	b := shTask("b", "echo b >> events", dir)
	b.DependsOn = []string{"base"}

	startRunner(t, base, a, b)
	waitUntil(t, "a and b", func() bool { return len(events(dir)) == 3 })
	time.Sleep(200 * time.Millisecond)
	if ev := events(dir); ev[0] != "base" || len(ev) != 3 {
		t.Errorf("want base once, first: %v", ev)
	}
}

func TestDeps_StopBeforeStartCancels(t *testing.T) {
	dir := t.TempDir()
	build := shTask("build", "sleep 0.4; echo build >> events", dir)
	app := shTask("app", "echo app >> events", dir)
	app.DependsOn = []string{"build"}

	r := startRunner(t, build, app)
	time.Sleep(100 * time.Millisecond)
	r.StopTask("app")
	waitUntil(t, "build", eventsEqual(dir, "build"))
	time.Sleep(200 * time.Millisecond)
	if ev := events(dir); len(ev) != 1 {
		t.Fatalf("stopped task started anyway: %v", ev)
	}

	// r schedules it again; build is already done, so it starts.
	r.RestartTask("app")
	waitUntil(t, "app after reschedule", eventsEqual(dir, "build", "app"))
}

func TestDeps_RestartAllRerunsInOrder(t *testing.T) {
	dir := t.TempDir()
	build := shTask("build", "sleep 0.2; echo build >> events", dir)
	app := shTask("app", "echo app >> events; sleep 30", dir)
	app.DependsOn = []string{"build"}

	r := startRunner(t, build, app)
	waitUntil(t, "first run", eventsEqual(dir, "build", "app"))
	r.RestartAll()
	waitUntil(t, "second run in order", eventsEqual(dir, "build", "app", "build", "app"))
}
