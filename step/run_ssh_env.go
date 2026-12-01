package step

import (
	"regexp"
	"sort"
	"strings"
)

// envNamePattern matches a POSIX shell variable name. Environment keys that do
// not match are skipped: they cannot be exported by a shell script, and
// keeping them would make the whole script fail with a syntax error.
var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// defaultSSHScriptShell is used when the step does not configure a shell.
const defaultSSHScriptShell = "/bin/sh"

// buildSSHEnvScript turns a step environment into a shell script that exports
// every variable before running the command.
//
// The ssh engine of go-zoox/command forwards the environment with
// `session.Setenv`, but sshd only accepts variables listed in `AcceptEnv`
// (usually just LANG/LC_*), and go-zoox/command ignores those errors. So the
// variables silently never arrive on the remote side: anything depending on
// the environment fails, most notably the registry login of service steps
// (`PIPELINE_SERVICE_REGISTRY`, `..._USER`, `..._PASS`) which then skips
// `docker login` and makes `docker stack deploy --with-registry-auth` use an
// empty docker config -> `no basic auth credentials`.
//
// Feeding the exports through the shell's stdin (`<shell> -s`) fixes that, and
// has the extra benefit of keeping secret values out of the remote argv, which
// shows up in `ps` and shell audit logs.
func buildSSHEnvScript(environment map[string]string, command string) string {
	keys := make([]string, 0, len(environment))
	for key := range environment {
		if !envNamePattern.MatchString(key) {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var sb strings.Builder
	for _, key := range keys {
		sb.WriteString("export ")
		sb.WriteString(key)
		sb.WriteString("=")
		sb.WriteString(shellSingleQuote(environment[key]))
		sb.WriteString("\n")
	}
	sb.WriteString(command)
	if !strings.HasSuffix(command, "\n") {
		sb.WriteString("\n")
	}

	return sb.String()
}

// shellSingleQuote quotes a value so a POSIX shell reads it literally.
func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// sshScriptCommand returns the command that consumes the script from stdin.
func sshScriptCommand(shell string) string {
	shell = strings.TrimSpace(shell)
	if shell == "" {
		shell = defaultSSHScriptShell
	}

	return shell + " -s"
}

// sshEnvScriptNeeded reports whether the step needs the ssh environment
// workaround: only the ssh engine (a plain shell session) is affected, the
// other engines carry the environment inside their own protocol.
func sshEnvScriptNeeded(engine string, environment map[string]string) bool {
	return engine == "ssh" && len(environment) != 0
}
