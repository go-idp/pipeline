package step

import (
	"strings"
	"testing"
)

func TestBuildSSHEnvScript(t *testing.T) {
	script := buildSSHEnvScript(map[string]string{
		"PIPELINE_SERVICE_REGISTRY":      "registry.ys.zcorky.com",
		"PIPELINE_SERVICE_REGISTRY_USER": "idp",
		"PIPELINE_SERVICE_REGISTRY_PASS": `se'cret`,
	}, "docker stack deploy -c compose.yml app")
	want := "export PIPELINE_SERVICE_REGISTRY='registry.ys.zcorky.com'\n" +
		"export PIPELINE_SERVICE_REGISTRY_PASS='se'\\''cret'\n" +
		"export PIPELINE_SERVICE_REGISTRY_USER='idp'\n" +
		"docker stack deploy -c compose.yml app\n"
	if script != want {
		t.Fatalf("unexpected script:\nwant: %q\ngot:  %q", want, script)
	}
}

func TestBuildSSHEnvScriptMultiLineValue(t *testing.T) {
	script := buildSSHEnvScript(map[string]string{
		"APP_CFG": "line1\nline2\n",
	}, "echo done")
	for _, want := range []string{"export APP_CFG='line1\nline2\n'\n", "echo done\n"} {
		if !strings.Contains(script, want) {
			t.Fatalf("script does not contain %q:\n%s", want, script)
		}
	}
}

func TestBuildSSHEnvScriptSkipsInvalidKeys(t *testing.T) {
	script := buildSSHEnvScript(map[string]string{
		"VALID":       "1",
		"invalid-key": "2",
		"1INVALID":    "3",
		"VALID_2":     "4",
		"with space":  "5",
	}, "run")
	if strings.Contains(script, "invalid-key") || strings.Contains(script, "1INVALID") || strings.Contains(script, "with space") {
		t.Fatalf("invalid keys must be skipped:\n%s", script)
	}
	for _, want := range []string{"export VALID='1'", "export VALID_2='4'"} {
		if !strings.Contains(script, want) {
			t.Fatalf("script does not contain %q:\n%s", want, script)
		}
	}
}

func TestBuildSSHEnvScriptEmptyEnvironment(t *testing.T) {
	if got := buildSSHEnvScript(nil, "echo hi"); got != "echo hi\n" {
		t.Fatalf("unexpected script: %q", got)
	}
	if got := buildSSHEnvScript(map[string]string{}, "echo hi\n"); got != "echo hi\n" {
		t.Fatalf("unexpected script: %q", got)
	}
}

func TestSSHScriptCommand(t *testing.T) {
	if got := sshScriptCommand(""); got != "/bin/sh -s" {
		t.Fatalf("unexpected command for empty shell: %q", got)
	}
	if got := sshScriptCommand("bash"); got != "bash -s" {
		t.Fatalf("unexpected command: %q", got)
	}
}

func TestSSHEnvScriptNeeded(t *testing.T) {
	env := map[string]string{"A": "1"}
	cases := []struct {
		engine string
		env    map[string]string
		want   bool
	}{
		{"ssh", env, true},
		{"ssh", nil, false},
		{"idp", env, false},
		{"host", env, false},
		{"docker", env, false},
	}
	for _, c := range cases {
		if got := sshEnvScriptNeeded(c.engine, c.env); got != c.want {
			t.Fatalf("sshEnvScriptNeeded(%q, %v) = %v, want %v", c.engine, c.env, got, c.want)
		}
	}
}
