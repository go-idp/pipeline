package step

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRedactEngine(t *testing.T) {
	cases := []struct {
		name   string
		engine string
		want   string
	}{
		{
			name:   "empty engine",
			engine: "",
			want:   "",
		},
		{
			name:   "non-url host engine",
			engine: "host",
			want:   "host",
		},
		{
			name:   "non-url docker engine",
			engine: "docker",
			want:   "docker",
		},
		{
			name:   "idps engine with client credentials",
			engine: "idps://client-id:client-secret@agent-build-standalone.idp:443",
			want:   "idps://client-id:***@agent-build-standalone.idp:443",
		},
		{
			name:   "idp engine with client credentials",
			engine: "idp://client-id:client-secret@agent-build:443",
			want:   "idp://client-id:***@agent-build:443",
		},
		{
			name:   "ssh engine with password",
			engine: "ssh://root:root-password@10.0.0.1:22",
			want:   "ssh://root:***@10.0.0.1:22",
		},
		{
			name:   "ssh engine without password",
			engine: "ssh://root@10.0.0.1:22",
			want:   "ssh://root@10.0.0.1:22",
		},
		{
			name:   "ssh engine with empty password",
			engine: "ssh://root:@10.0.0.1:22",
			want:   "ssh://root:***@10.0.0.1:22",
		},
		{
			name:   "password containing at sign",
			engine: "ssh://root:p@ssw0rd@10.0.0.1:22",
			want:   "ssh://root:***@10.0.0.1:22",
		},
		{
			name:   "password containing colon",
			engine: "ssh://root:pa:ss:word@10.0.0.1:22",
			want:   "ssh://root:***@10.0.0.1:22",
		},
		{
			name:   "password with percent-encoded at sign",
			engine: "idps://client-id:sec%40ret@agent:443",
			want:   "idps://client-id:***@agent:443",
		},
		{
			name:   "password with percent-encoded plus",
			engine: "idps://client-id:a%2Bb%2Fc@agent:443",
			want:   "idps://client-id:***@agent:443",
		},
		{
			name:   "ssh private_key base64 password",
			engine: "ssh://private_key:LS0tLS1CRUdJTiBSU0EgUFJJVkFURSBLRVktLS0tLQ==@10.0.0.1:22",
			want:   "ssh://private_key:***@10.0.0.1:22",
		},
		{
			name:   "ssh private_key base64 password containing slash (unparseable)",
			engine: "ssh://private_key:ab/cd+ef==@10.0.0.1:22",
			want:   "ssh://private_key:***@10.0.0.1:22",
		},
		{
			name:   "parse failure due to invalid percent escape",
			engine: "ssh://root:pa%zzword@10.0.0.1:22",
			want:   "ssh://root:***@10.0.0.1:22",
		},
		{
			name:   "engine with path keeps path",
			engine: "idps://client-id:client-secret@agent:443/some/path",
			want:   "idps://client-id:***@agent:443/some/path",
		},
		{
			name:   "engine without port",
			engine: "idps://client-id:client-secret@agent",
			want:   "idps://client-id:***@agent",
		},
		{
			name:   "no scheme is unchanged",
			engine: "://user:password@host:22",
			want:   "://user:password@host:22",
		},
		{
			name:   "url without userinfo is unchanged",
			engine: "ssh://10.0.0.1:22",
			want:   "ssh://10.0.0.1:22",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := redactEngine(c.engine)
			if got != c.want {
				t.Fatalf("redactEngine(%q) = %q, want %q", c.engine, got, c.want)
			}

			// The redaction must be idempotent.
			if again := redactEngine(got); again != got {
				t.Fatalf("redactEngine is not idempotent: %q -> %q", got, again)
			}
		})
	}
}

func TestRedactEngine_NeverLeaksPassword(t *testing.T) {
	const secret = "s3cr3t-P@ss:w0rd/%2F"
	engines := []string{
		"idps://client-id:" + secret + "@agent:443",
		"idp://client-id:" + secret + "@agent:443",
		"ssh://root:" + secret + "@agent:22",
		"ssh://private_key:" + secret + "@agent:22",
	}

	for _, engine := range engines {
		got := redactEngine(engine)
		if strings.Contains(got, secret) {
			t.Fatalf("redacted engine still contains the secret: %q -> %q", engine, got)
		}
		if !strings.Contains(got, "***") {
			t.Fatalf("redacted engine is missing the mask: %q -> %q", engine, got)
		}
	}
}

// TestStepSetup_ServiceEngineLogRedacted asserts that the step setup log (which
// ends up in the deployment logs) never contains the engine password.
func TestStepSetup_ServiceEngineLogRedacted(t *testing.T) {
	const secret = "agent-client-secret"
	const registryPassword = "registry-password"

	var out bytes.Buffer
	s := &Step{
		Name:   "deploy",
		Engine: "idps://client-id:" + secret + "@agent-build-standalone:443",
		Service: &Service{
			Type:                  "docker-compose",
			Name:                  "proj",
			Config:                "services:\n  web:\n    image: nginx:alpine\n",
			ImageRegistry:         "registry.example.com",
			ImageRegistryUsername: "user",
			ImageRegistryPassword: registryPassword,
		},
	}
	s.SetStdout(&out)

	if err := s.Setup("step-1"); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}

	logs := out.String()
	if strings.Contains(logs, secret) {
		t.Fatalf("setup log leaked the engine password:\n%s", logs)
	}
	if strings.Contains(logs, registryPassword) {
		t.Fatalf("setup log leaked the registry password:\n%s", logs)
	}
	if !strings.Contains(logs, "engine: idps://client-id:***@agent-build-standalone:443") {
		t.Fatalf("setup log is missing the redacted engine:\n%s", logs)
	}
}

// TestStepRun_UnsupportedEngineErrorRedacted asserts that the run error for an
// unsupported engine URI does not carry the raw password.
func TestStepRun_UnsupportedEngineErrorRedacted(t *testing.T) {
	const secret = "unsupported-secret"

	var out bytes.Buffer
	s := &Step{
		Name:    "run",
		Command: "true",
		Engine:  "ftp://user:" + secret + "@host:22",
	}
	s.SetStdout(&out)

	if err := s.Setup("step-1"); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}

	err := s.Run(context.Background())
	if err == nil {
		t.Fatalf("Run() should fail for an unsupported engine")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("run error leaked the engine password: %v", err)
	}
	if !strings.Contains(err.Error(), "ftp://user:***@host:22") {
		t.Fatalf("run error is missing the redacted engine: %v", err)
	}
}
