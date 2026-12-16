package runner

import (
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/altlimit/taskr/config"
)

// shellKind groups shells by how they take a command line and quote args.
type shellKind int

const (
	kindPosix      shellKind = iota // sh, bash, zsh, ...: -c, '…' quoting
	kindCmd                         // cmd.exe: /d /c, "…" quoting
	kindPowerShell                  // powershell.exe, pwsh: -Command, '…' quoting
	kindWSL                         // wsl.exe: -e
)

// quoteOptions mirrors VS Code's per-shell ShellQuotingOptions.
type quoteOptions struct {
	escapeChar    string // character used for "escape" quoting
	charsToEscape string // characters escaped by "escape" quoting
	strong        string // strong quote, e.g. '
	weak          string // weak quote, e.g. "
}

var (
	quoteCmd        = quoteOptions{escapeChar: "^", charsToEscape: " ", strong: `"`, weak: `"`}
	quotePowerShell = quoteOptions{escapeChar: "`", charsToEscape: " \"'()", strong: "'", weak: `"`}
	quotePosix      = quoteOptions{escapeChar: `\`, charsToEscape: ` "'`, strong: "'", weak: `"`}
)

func (k shellKind) quoting() quoteOptions {
	switch k {
	case kindCmd:
		return quoteCmd
	case kindPowerShell:
		return quotePowerShell
	default:
		return quotePosix
	}
}

// shellInvocation is how to launch a shell task.
type shellInvocation struct {
	Path string   // shell executable
	Args []string // argv after Path, each escaped normally by os/exec
	// Raw, when set, is the complete Windows command line to pass verbatim
	// (SysProcAttr.CmdLine). cmd.exe and wsl.exe parse their own command
	// line, so the usual argv escaping would corrupt quotes in the task.
	Raw string
}

// shellEnv abstracts the bits of the environment the shell choice depends on,
// so it can be tested for any OS.
type shellEnv struct {
	goos     string
	getenv   func(string) string
	lookPath func(string) (string, error)
}

func hostShellEnv() shellEnv {
	return shellEnv{goos: runtime.GOOS, getenv: os.Getenv, lookPath: exec.LookPath}
}

// classifyShell decides the shell kind from the executable's base name.
func classifyShell(executable, goos string) shellKind {
	base := executable
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	base = strings.TrimSuffix(strings.ToLower(base), ".exe")
	switch base {
	case "cmd":
		return kindCmd
	case "powershell", "pwsh":
		return kindPowerShell
	case "wsl":
		return kindWSL
	case "sh", "bash", "zsh", "dash", "ksh", "ash", "fish":
		return kindPosix
	}
	if goos == "windows" {
		return kindCmd
	}
	return kindPosix
}

// defaultShell picks the shell VS Code would use with no options.shell and no
// terminal settings: PowerShell on Windows (PowerShell 7 if installed), the
// user's $SHELL elsewhere.
func defaultShell(env shellEnv) string {
	if env.goos == "windows" {
		for _, candidate := range []string{"pwsh.exe", "powershell.exe"} {
			if p, err := env.lookPath(candidate); err == nil {
				return p
			}
		}
		if comspec := env.getenv("ComSpec"); comspec != "" {
			return comspec
		}
		return "cmd.exe"
	}
	if sh := env.getenv("SHELL"); sh != "" {
		if _, err := env.lookPath(sh); err == nil {
			return sh
		}
	}
	return "/bin/sh"
}

// defaultShellArgs are the args placed before the command line.
func defaultShellArgs(kind shellKind) []string {
	switch kind {
	case kindCmd:
		return []string{"/d", "/s", "/c"}
	case kindPowerShell:
		return []string{"-Command"}
	case kindWSL:
		return []string{"-e"}
	default:
		return []string{"-c"}
	}
}

// buildShellInvocation resolves the shell for a shell-type task and the
// command line to hand it, following VS Code:
//
//   - shell: options.shell.executable, else the platform default.
//   - args: with an executable and args given, exactly those args; otherwise
//     any options.shell.args followed by the shell's usual args (-c,
//     -Command, /d /s /c, -e). VS Code needs both executable and args to
//     work; taskr fills in the args when only the executable is given.
//   - command line: built and quoted by buildCommandLine.
func buildShellInvocation(tc config.TaskConfig, env shellEnv) shellInvocation {
	exe := tc.Shell.Executable
	if exe == "" {
		exe = defaultShell(env)
	}
	kind := classifyShell(exe, env.goos)

	var shellArgs []string
	customArgs := tc.Shell.Executable != "" && tc.Shell.Args != nil
	if customArgs {
		shellArgs = append(shellArgs, tc.Shell.Args...)
	} else {
		shellArgs = append(append(shellArgs, tc.Shell.Args...), defaultShellArgs(kind)...)
	}

	line, commandQuoted, argQuoted := buildCommandLine(kind, tc.Command, tc.CommandQuoting, tc.Args, tc.ArgQuoting)

	if env.goos == "windows" && (kind == kindCmd || kind == kindWSL) {
		if kind == kindCmd {
			if !customArgs {
				// Default args include /s: cmd strips exactly the outer pair
				// of quotes and runs the rest unchanged.
				line = `"` + line + `"`
			} else if commandQuoted && argQuoted {
				// VS Code's rule for cmd without /s, where cmd strips the
				// first and last quote of a line that starts with one.
				line = `"` + line + `"`
			}
		}
		raw := quoteWindowsPath(exe)
		if len(shellArgs) > 0 {
			raw += " " + strings.Join(shellArgs, " ")
		}
		raw += " " + line
		return shellInvocation{Path: exe, Raw: raw}
	}

	return shellInvocation{Path: exe, Args: append(shellArgs, line)}
}

func quoteWindowsPath(p string) string {
	if strings.ContainsAny(p, " \t") && !strings.HasPrefix(p, `"`) {
		return `"` + p + `"`
	}
	return p
}

// buildCommandLine joins command and args into one command line for the
// shell, quoting the way VS Code's terminal task system does. It also reports
// whether the command and any arg ended up quoted.
func buildCommandLine(kind shellKind, command, commandQuoting string, args, argQuoting []string) (line string, commandQuoted, argQuoted bool) {
	// A plain command with no args is the whole command line already
	// (e.g. "npm run build"), so it is passed through untouched.
	if len(args) == 0 && commandQuoting == "" {
		return command, false, false
	}

	q := kind.quoting()
	parts := make([]string, 0, len(args)+1)

	cmdPart, commandQuoted := quoteArg(q, command, commandQuoting)
	parts = append(parts, cmdPart)
	for i, a := range args {
		quoting := ""
		if i < len(argQuoting) {
			quoting = argQuoting[i]
		}
		part, quoted := quoteArg(q, a, quoting)
		parts = append(parts, part)
		argQuoted = argQuoted || quoted
	}
	line = strings.Join(parts, " ")

	// A quoted string on its own is just a value in PowerShell; the call
	// operator makes it run.
	if kind == kindPowerShell && commandQuoted {
		line = "& " + line
	}
	return line, commandQuoted, argQuoted
}

// quoteArg quotes one value. Plain values are strongly quoted only when they
// contain an unquoted, unescaped space; explicit quoting is applied as asked.
func quoteArg(q quoteOptions, value, quoting string) (string, bool) {
	switch strings.ToLower(quoting) {
	case "strong":
		return q.strong + value + q.strong, true
	case "weak":
		return q.weak + value + q.weak, true
	case "escape":
		var b strings.Builder
		for _, r := range value {
			if strings.ContainsRune(q.charsToEscape, r) {
				b.WriteString(q.escapeChar)
			}
			b.WriteRune(r)
		}
		return b.String(), true
	}
	if needsQuotes(q, value) {
		return q.strong + value + q.strong, true
	}
	return value, false
}

// needsQuotes reports whether value has a space outside quotes and escapes.
// A value already wrapped in matching quotes is left alone.
func needsQuotes(q quoteOptions, value string) bool {
	if len(value) >= 2 {
		first := value[:1]
		if (first == q.strong || first == q.weak) && value[len(value)-1:] == first {
			return false
		}
	}
	quote := ""
	for i := 0; i < len(value); i++ {
		ch := value[i : i+1]
		switch {
		case quote != "":
			if ch == quote {
				quote = ""
			}
		case ch == q.escapeChar:
			i++
		case ch == q.strong || ch == q.weak:
			quote = ch
		case ch == " ":
			return true
		}
	}
	return false
}
