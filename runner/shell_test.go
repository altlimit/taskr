package runner

import (
	"errors"
	"reflect"
	"testing"

	"github.com/altlimit/taskr/config"
)

func fakeEnv(goos string, vars map[string]string, onPath ...string) shellEnv {
	return shellEnv{
		goos:   goos,
		getenv: func(k string) string { return vars[k] },
		lookPath: func(name string) (string, error) {
			for _, p := range onPath {
				if p == name {
					return `C:\bin\` + name, nil
				}
			}
			return "", errors.New("not found")
		},
	}
}

func TestClassifyShell(t *testing.T) {
	tests := []struct {
		exe  string
		goos string
		want shellKind
	}{
		{`C:\Windows\System32\cmd.exe`, "windows", kindCmd},
		{"cmd", "windows", kindCmd},
		{`C:\Program Files\PowerShell\7\pwsh.exe`, "windows", kindPowerShell},
		{"powershell.exe", "windows", kindPowerShell},
		{`C:\Program Files\Git\bin\bash.exe`, "windows", kindPosix},
		{"wsl.exe", "windows", kindWSL},
		{`C:\tools\unknown.exe`, "windows", kindCmd},
		{"/bin/zsh", "linux", kindPosix},
		{"/usr/local/bin/pwsh", "darwin", kindPowerShell},
		{"/opt/weird-shell", "linux", kindPosix},
	}
	for _, tt := range tests {
		if got := classifyShell(tt.exe, tt.goos); got != tt.want {
			t.Errorf("classifyShell(%q, %s) = %v, want %v", tt.exe, tt.goos, got, tt.want)
		}
	}
}

func TestDefaultShell(t *testing.T) {
	if got := defaultShell(fakeEnv("windows", nil, "pwsh.exe", "powershell.exe")); got != `C:\bin\pwsh.exe` {
		t.Errorf("windows with pwsh: got %q", got)
	}
	if got := defaultShell(fakeEnv("windows", nil, "powershell.exe")); got != `C:\bin\powershell.exe` {
		t.Errorf("windows without pwsh: got %q", got)
	}
	if got := defaultShell(fakeEnv("windows", map[string]string{"ComSpec": `C:\Windows\system32\cmd.exe`})); got != `C:\Windows\system32\cmd.exe` {
		t.Errorf("windows without powershell: got %q", got)
	}
	if got := defaultShell(fakeEnv("linux", map[string]string{"SHELL": "/bin/zsh"}, "/bin/zsh")); got != "/bin/zsh" {
		t.Errorf("linux with $SHELL: got %q", got)
	}
	if got := defaultShell(fakeEnv("linux", map[string]string{"SHELL": "/missing/fish"})); got != "/bin/sh" {
		t.Errorf("linux with missing $SHELL: got %q", got)
	}
}

func TestBuildCommandLine(t *testing.T) {
	tests := []struct {
		name       string
		kind       shellKind
		command    string
		cmdQuoting string
		args       []string
		argQuoting []string
		want       string
	}{
		{"no args passes command through", kindPowerShell,
			`& 'C:\Program Files\MSBuild\MSBuild.exe' Agent.csproj /p:Configuration=Release`, "", nil, nil,
			`& 'C:\Program Files\MSBuild\MSBuild.exe' Agent.csproj /p:Configuration=Release`},
		{"no args with spaces is not quoted", kindPosix, "npm run build", "", nil, nil, "npm run build"},
		{"plain args unquoted", kindPosix, "go", "", []string{"build", "./..."}, nil, "go build ./..."},
		{"posix arg with space strong-quoted", kindPosix, "echo", "", []string{"hello world"}, nil, "echo 'hello world'"},
		{"cmd arg with space", kindCmd, "echo", "", []string{"hello world"}, nil, `echo "hello world"`},
		{"powershell quoted command gets call operator", kindPowerShell,
			`C:\Program Files\MSBuild\MSBuild.exe`, "", []string{"Agent.csproj", "/p:Configuration=Release"}, nil,
			`& 'C:\Program Files\MSBuild\MSBuild.exe' Agent.csproj /p:Configuration=Release`},
		{"quoted part of arg untouched", kindPosix, "go", "", []string{"build", `-ldflags="-s -w"`}, nil, `go build -ldflags="-s -w"`},
		{"space outside quotes quotes whole arg", kindPosix, "go", "", []string{`-ldflags "-s -w"`}, nil, `go '-ldflags "-s -w"'`},
		{"fully quoted arg untouched", kindPosix, "echo", "", []string{"'a b'"}, nil, "echo 'a b'"},
		{"escaped space not quoted", kindPosix, "ls", "", []string{`my\ dir`}, nil, `ls my\ dir`},
		{"explicit weak quoting", kindPosix, "echo", "", []string{"$HOME"}, []string{"weak"}, `echo "$HOME"`},
		{"explicit escape quoting powershell", kindPowerShell, "echo", "", []string{"a b(c)"}, []string{"escape"}, "echo a` b`(c`)"},
		{"explicit strong command quoting without args", kindPosix, "my tool", "strong", nil, nil, "'my tool'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, _ := buildCommandLine(tt.kind, tt.command, tt.cmdQuoting, tt.args, tt.argQuoting)
			if got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestBuildShellInvocation(t *testing.T) {
	msbuild := `& 'C:\Program Files\MSBuild.exe' Agent.csproj /p:Configuration=Release`

	t.Run("windows default is powershell", func(t *testing.T) {
		inv := buildShellInvocation(config.TaskConfig{Command: msbuild}, fakeEnv("windows", nil, "powershell.exe"))
		want := shellInvocation{Path: `C:\bin\powershell.exe`, Args: []string{"-Command", msbuild}}
		if !reflect.DeepEqual(inv, want) {
			t.Errorf("got %+v, want %+v", inv, want)
		}
	})

	t.Run("windows options.shell cmd uses raw command line", func(t *testing.T) {
		tc := config.TaskConfig{Command: "echo", Args: []string{"a b"}, Shell: config.ShellConfig{Executable: "cmd.exe"}}
		inv := buildShellInvocation(tc, fakeEnv("windows", nil))
		want := shellInvocation{Path: "cmd.exe", Raw: `cmd.exe /d /s /c "echo "a b""`}
		if !reflect.DeepEqual(inv, want) {
			t.Errorf("got %+v, want %+v", inv, want)
		}
	})

	t.Run("windows cmd with own args follows VS Code", func(t *testing.T) {
		tc := config.TaskConfig{
			Command: `C:\Program Files\tool.exe`, Args: []string{"a b"},
			Shell: config.ShellConfig{Executable: `C:\Windows\System32\cmd.exe`, Args: []string{"/d", "/c"}},
		}
		inv := buildShellInvocation(tc, fakeEnv("windows", nil))
		want := `C:\Windows\System32\cmd.exe /d /c ""C:\Program Files\tool.exe" "a b""`
		if inv.Raw != want {
			t.Errorf("got  %s\nwant %s", inv.Raw, want)
		}
	})

	t.Run("args without executable go before the defaults", func(t *testing.T) {
		tc := config.TaskConfig{Command: "Get-Date", Shell: config.ShellConfig{Args: []string{"-NoProfile"}}}
		inv := buildShellInvocation(tc, fakeEnv("windows", nil, "pwsh.exe"))
		want := []string{"-NoProfile", "-Command", "Get-Date"}
		if !reflect.DeepEqual(inv.Args, want) {
			t.Errorf("got %v, want %v", inv.Args, want)
		}
	})

	t.Run("executable and args replace the defaults", func(t *testing.T) {
		tc := config.TaskConfig{Command: "make", Shell: config.ShellConfig{Executable: "/bin/bash", Args: []string{"-lc"}}}
		inv := buildShellInvocation(tc, fakeEnv("linux", nil))
		want := shellInvocation{Path: "/bin/bash", Args: []string{"-lc", "make"}}
		if !reflect.DeepEqual(inv, want) {
			t.Errorf("got %+v, want %+v", inv, want)
		}
	})

	t.Run("git bash on windows passes argv", func(t *testing.T) {
		tc := config.TaskConfig{Command: "ls -la", Shell: config.ShellConfig{Executable: `C:\Program Files\Git\bin\bash.exe`}}
		inv := buildShellInvocation(tc, fakeEnv("windows", nil))
		want := shellInvocation{Path: `C:\Program Files\Git\bin\bash.exe`, Args: []string{"-c", "ls -la"}}
		if !reflect.DeepEqual(inv, want) {
			t.Errorf("got %+v, want %+v", inv, want)
		}
	})

	t.Run("linux default is $SHELL", func(t *testing.T) {
		inv := buildShellInvocation(config.TaskConfig{Command: "echo hi"}, fakeEnv("linux", map[string]string{"SHELL": "/bin/bash"}, "/bin/bash"))
		want := shellInvocation{Path: "/bin/bash", Args: []string{"-c", "echo hi"}}
		if !reflect.DeepEqual(inv, want) {
			t.Errorf("got %+v, want %+v", inv, want)
		}
	})
}
