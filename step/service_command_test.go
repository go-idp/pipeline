package step

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestServiceUsesCommand(t *testing.T) {
	cases := []struct {
		name   string
		step   *Step
		expect bool
	}{
		{name: "nil service", step: &Step{Engine: "ssh://u:p@h:22"}, expect: false},
		{name: "empty engine", step: &Step{Engine: "", Service: &Service{}}, expect: false},
		{name: "host engine", step: &Step{Engine: "host", Service: &Service{}}, expect: false},
		{name: "host literal", step: &Step{Engine: "host", Service: &Service{}}, expect: false},
		{name: "ssh engine", step: &Step{Engine: "ssh://user:pass@10.0.0.2:22", Service: &Service{}}, expect: true},
		{name: "idp engine", step: &Step{Engine: "idp://user:pass@10.0.0.2:8838", Service: &Service{}}, expect: true},
		{name: "docker engine", step: &Step{Engine: "docker://host", Service: &Service{}}, expect: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.step.serviceUsesCommand(); got != c.expect {
				t.Fatalf("serviceUsesCommand(%q) = %v, want %v", c.step.Engine, got, c.expect)
			}
		})
	}
}

func TestBuildServiceCommandCompose(t *testing.T) {
	s := &Step{Service: &Service{
		Type:                  "docker-compose",
		Name:                  "my-task-10086",
		Config:                "services:\n  web:\n    image: nginx:alpine",
		Timeout:               120,
		ImageRegistry:         "registry.example.com",
		ImageRegistryUsername: "deploy",
		ImageRegistryPassword: "secret",
	}}

	cmd, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, want := range []string{
		"docker compose -f",
		"-p 'my-task-10086'",
		"up -d --wait --wait-timeout 120",
		"docker login",
		"--password-stdin",
		"PIPELINE_SERVICE_REGISTRY_PASS",
		"PIPELINE_SERVICE_EOF",
		"set -e",
		// docker compose (v2) preferred; fall back to docker-compose (v1); else
		// fail with install guidance.
		"docker compose version",
		"command -v docker-compose",
		"falling back to 'docker-compose' (v1)",
		"sudo apt-get install docker-compose-plugin",
		"brew install docker-compose",
		"exit 1",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("compose command missing %q\ncommand:\n%s", want, cmd)
		}
	}

	if strings.Contains(cmd, "secret") {
		t.Errorf("registry password leaked into command:\n%s", cmd)
	}
}

func TestBuildServiceCommandSwarm(t *testing.T) {
	s := &Step{Service: &Service{
		Type:    "docker-swarm",
		Name:    "my-stack",
		Config:  "services:\n  web:\n    image: nginx:alpine\n    deploy:\n      replicas: 2",
		Timeout: 150,
	}}

	cmd, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, want := range []string{
		"docker stack deploy --detach=false --prune --with-registry-auth -c",
		"docker stack deploy --prune --with-registry-auth -c",
		"'my-stack'",
		"docker stack deploy --help",
		"grep -q -- '--detach'",
		"PIPELINE_STACK='my-stack'",
		"com.docker.stack.namespace=$PIPELINE_STACK",
		"date +%s",
		"PIPELINE_DEADLINE",
		"docker service ls",
		"RUNNING=${REPLICAS%%/*}",
		"sleep 6",
		"PIPELINE_SERVICE_EOF",
		// failure diagnostics: the deploy path must not fail with a bare
		// "exit status 1" — it collects and prints why the stack did not come up.
		"if ! docker stack deploy --detach=false --prune --with-registry-auth -c",
		"if ! docker stack deploy --prune --with-registry-auth -c",
		"pipeline_swarm_failure_diagnostics() {",
		"docker-swarm: ---- failure diagnostics (stack: $PIPELINE_STACK) ----",
		"docker-swarm: ---- end of failure diagnostics ----",
		"docker-swarm: likely failure cause:",
		"docker service inspect \"$PIPELINE_SVC\" --format 'docker-swarm: {{json .UpdateStatus}}'",
		"docker service ps --no-trunc \"$PIPELINE_SVC\"",
		`docker ps -a --filter "label=com.docker.swarm.service.name=$PIPELINE_SVC"`,
		`docker inspect --format 'docker-swarm: container {{.Id}} state={{.State.Status}} exit={{.State.ExitCode}} oom={{.State.OOMKilled}} err={{.State.Error}}'`,
		"docker logs --tail 100 \"$PIPELINE_CID\"",
		"docker service logs --tail 100 \"$PIPELINE_SVC\"",
		"docker-swarm: recovery: fix the cause and re-deploy",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("swarm command missing %q\ncommand:\n%s", want, cmd)
		}
	}
}

// TestSwarmFailureDiagnosticsCalledAtEveryFailurePoint guards the diagnostics
// being wired into *every* docker-swarm failure path: the `--detach=false`
// deploy, the detached fallback deploy, and the readiness-poll timeout. A
// missing call means a failure that prints only "startup timeout" again.
func TestSwarmFailureDiagnosticsCalledAtEveryFailurePoint(t *testing.T) {
	s := &Step{Service: &Service{
		Type:    "docker-swarm",
		Name:    "my-stack",
		Config:  "services:\n  web:\n    image: nginx:alpine",
		Timeout: 150,
	}}

	cmd, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	call := "pipeline_swarm_failure_diagnostics 'my-stack'"
	if got := strings.Count(cmd, call); got != 3 {
		t.Errorf("expected 3 diagnostics calls (detach deploy / fallback deploy / readiness timeout), got %d\ncommand:\n%s", got, cmd)
	}
}

// TestSwarmDeployDetachProbe guards the regression where the generated swarm
// command chose `docker stack deploy --detach=false` by parsing a hard-coded
// docker version (>= 17.05). `--detach` for `docker stack deploy` was only added
// in Docker Engine 26.0.0, so that probe wrongly used `--detach=false` on
// docker < 26.0 and failed with "unknown flag: --detach" (exit 125). The command
// must probe `--detach` support via `docker stack deploy --help` instead of a
// version string.
func TestSwarmDeployDetachProbe(t *testing.T) {
	s := &Step{Service: &Service{
		Type:    "docker-swarm",
		Name:    "stack-x",
		Config:  "services:\n  web:\n    image: nginx:alpine",
		Timeout: 90,
	}}

	cmd, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, want := range []string{
		"docker stack deploy --help",
		"grep -q -- '--detach'",
		"docker stack deploy --detach=false --prune --with-registry-auth -c",
		"docker stack deploy --prune --with-registry-auth -c",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("swarm command missing %q\ncommand:\n%s", want, cmd)
		}
	}

	// The old version-string probe must be gone: `--detach` for `docker stack
	// deploy` only is only supported from Docker Engine 26.0.0.
	for _, old := range []string{"docker version --format", "17.05", "PIPELINE_SWARM_VERSION"} {
		if strings.Contains(cmd, old) {
			t.Errorf("swarm command still uses version-string probe %q\ncommand:\n%s", old, cmd)
		}
	}
}

func TestBuildServiceCommandKube(t *testing.T) {
	s := &Step{Service: &Service{
		Type: "kubernetes",
		Config: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  selector:
    matchLabels:
      app: web
  template:
    metadata:
      labels:
        app: web
    spec:
      containers:
        - name: web
          image: nginx:alpine
`,
		Namespace:  "demo",
		Kubeconfig: "/tmp/kubeconfig",
		Timeout:    90,
	}}

	cmd, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, want := range []string{
		`export KUBECONFIG="/tmp/kubeconfig"`,
		`kubectl -n 'demo' apply -f "$PIPELINE_SERVICE_FILE"`,
		`pipeline_kube_wait 'demo' 'web'`,
		`PIPELINE_KUBE_DEADLINE=$(( $(date +%s) + 90 ))`,
		`rollout status "deployment/$_name"`,
		"PIPELINE_SERVICE_EOF",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("kube command missing %q\ncommand:\n%s", want, cmd)
		}
	}
	for _, unwanted := range []string{
		"deployment --all",
		"-n 'default'",
	} {
		if strings.Contains(cmd, unwanted) {
			t.Errorf("kube command should not contain %q\ncommand:\n%s", unwanted, cmd)
		}
	}
}

func TestSetup_RemoteServiceSetsCommand(t *testing.T) {
	s := &Step{
		Name:   "deploy",
		Engine: "ssh://user:pass@10.0.0.2:22",
		Service: &Service{
			Type:                  "docker-compose",
			Name:                  "stack-x",
			Config:                "services:\n  web:\n    image: nginx:alpine",
			ImageRegistry:         "registry.example.com",
			ImageRegistryUsername: "deploy",
			ImageRegistryPassword: "s3cret",
		},
	}

	if err := s.Setup("0"); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}

	if s.Command == "" {
		t.Fatal("remote service should populate s.Command")
	}
	if !strings.Contains(s.Command, "docker compose -f") {
		t.Errorf("expected docker compose command, got:\n%s", s.Command)
	}
	// registry credentials are forwarded via env, never inside the command
	if _, ok := s.Environment["PIPELINE_SERVICE_REGISTRY_PASS"]; !ok {
		t.Error("expected registry password env to be set")
	}
	if strings.Contains(s.Command, "s3cret") {
		t.Errorf("registry password leaked into command:\n%s", s.Command)
	}
}

func TestSetup_LocalServiceStaysSdk(t *testing.T) {
	s := &Step{
		Name: "deploy",
		Service: &Service{
			Type:   "docker-compose",
			Name:   "stack-x",
			Config: "services: {}",
		},
	}

	if err := s.Setup("0"); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}

	// a local (engine empty / host) service runs the Go SDK, so no command is set
	if s.Command != "" {
		t.Errorf("local service should not set a command (SDK path), got %q", s.Command)
	}
}

func TestEngineVersionAtLeast(t *testing.T) {
	cases := []struct {
		version      string
		major, minor int
		expect       bool
	}{
		{"27.3.1", 26, 0, true},
		{"26.0.0", 26, 0, true},
		{"26.1.0", 26, 0, true},
		{"25.0.6", 26, 0, false},
		{"24.0.7", 26, 0, false},
		{"20.10.22", 26, 0, false},
		{"17.05.0-ce", 26, 0, false},
		{"1.13.1", 26, 0, false},
		{"", 26, 0, false},
		{"abc", 26, 0, false},
	}
	for _, c := range cases {
		if got := engineVersionAtLeast(c.version, c.major, c.minor); got != c.expect {
			t.Errorf("engineVersionAtLeast(%q, %d, %d) = %v, want %v", c.version, c.major, c.minor, got, c.expect)
		}
	}
}

// TestServiceCommand_PathBootstrap guards the regression where the generated
// remote command ran `docker` / `kubectl` before ensuring the binary is on PATH.
// A non-login /bin/sh (used by the remote engine/agent) does not include the
// Homebrew bin dirs on macOS, so docker installed at /opt/homebrew/bin (Apple
// Silicon) or /usr/local/bin (Intel) is "command not found" (exit 127). The
// command must prepend those dirs to PATH when the binary is missing.
func TestServiceCommand_PathBootstrap(t *testing.T) {
	t.Run("docker (compose/swarm)", func(t *testing.T) {
		s := &Step{Service: &Service{
			Type:    "docker-swarm",
			Name:    "my-stack",
			Config:  "services:\n  web:\n    image: nginx:alpine",
			Timeout: 60,
		}}
		cmd, err := s.buildServiceCommand()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, want := range []string{
			"command -v docker",
			"/opt/homebrew/bin",
			"/usr/local/bin",
			`export PATH="$_bin:$PATH"`,
		} {
			if !strings.Contains(cmd, want) {
				t.Errorf("command missing %q\ncommand:\n%s", want, cmd)
			}
		}
	})

	t.Run("kubectl (k8s)", func(t *testing.T) {
		s := &Step{Service: &Service{
			Type:    "kubernetes",
			Config:  "apiVersion: v1\nkind: Service\nmetadata:\n  name: web",
			Timeout: 60,
		}}
		cmd, err := s.buildServiceCommand()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(cmd, "command -v kubectl") {
			t.Errorf("kube command missing kubectl path bootstrap\ncommand:\n%s", cmd)
		}
	})
}

// TestServiceCommand_DockerHostDiscovery guards the regression where the
// generated remote command ran `docker` without pointing DOCKER_HOST at the
// daemon socket. On macOS the daemon socket is not at /var/run/docker.sock
// (Docker Desktop / OrbStack / Colima put it under the user's home), so the CLI
// fell back to the default context and failed with
// "failed to connect to the docker API at unix:///var/run/docker.sock ... no
// such file or directory". The command must probe the common socket paths (and
// the macOS console user's home / all /Users/* homes as a fallback), export
// DOCKER_HOST, and when the current HOME is not writable (e.g. /root) switch
// HOME to the docker user's home derived from the socket path so docker login /
// Compose plugin discovery work under one home.
func TestServiceCommand_DockerHostDiscovery(t *testing.T) {
	types := []string{"docker-compose", "docker-swarm"}
	for _, typ := range types {
		t.Run(typ, func(t *testing.T) {
			s := &Step{Service: &Service{
				Type:    typ,
				Name:    "my-task",
				Config:  "services:\n  web:\n    image: nginx:alpine",
				Timeout: 60,
			}}

			cmd, err := s.buildServiceCommand()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			for _, want := range []string{
				`if [ -z "$DOCKER_HOST" ]`,
				`"$_home/.docker/run/docker.sock"`,
				`"$_home/.orbstack/run/docker.sock"`,
				`"$_home/.colima/default/docker.sock"`,
				`"$_home/.colima"/*/docker.sock`,
				`stat -f '%Su' /dev/console`,
				`export DOCKER_HOST="unix://$_sock"`,
				`[ -S /var/run/docker.sock ]`,
				`/Users/*`,
				`[ ! -w "${HOME:-/}" ]`,
				`export HOME="/Users/${_u%%/*}"`,
			} {
				if !strings.Contains(cmd, want) {
					t.Errorf("command missing %q\ncommand:\n%s", want, cmd)
				}
			}
		})
	}
}

func TestBuildServiceCommandKubeUsesContextNamespaceWhenUnset(t *testing.T) {
	s := &Step{Service: &Service{
		Type: "k8s",
		Config: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  selector:
    matchLabels:
      app: web
  template:
    metadata:
      labels:
        app: web
    spec:
      containers:
        - name: web
          image: nginx:alpine
`,
		Timeout: 60,
	}}

	cmd, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if strings.Contains(cmd, "-n 'default'") {
		t.Errorf("command must not hard-code the default namespace:\n%s", cmd)
	}
	if !strings.Contains(cmd, `kubectl apply -f "$PIPELINE_SERVICE_FILE"`) {
		t.Errorf("apply should use the kubeconfig context when no namespace is set:\n%s", cmd)
	}
	if !strings.Contains(cmd, `pipeline_kube_wait '' 'web'`) {
		t.Errorf("readiness should also use the kubeconfig context:\n%s", cmd)
	}
}

func TestBuildServiceCommandKubeReadinessPerManifestNamespace(t *testing.T) {
	s := &Step{Service: &Service{
		Type: "kubernetes",
		Config: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: idp-k8s-test
spec:
  template:
    spec:
      containers:
        - name: web
          image: nginx:alpine
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: worker
spec:
  template:
    spec:
      containers:
        - name: worker
          image: nginx:alpine
`,
		Timeout: 45,
	}}

	cmd, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, want := range []string{
		`pipeline_kube_wait 'idp-k8s-test' 'web'`,
		`pipeline_kube_wait '' 'worker'`,
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("kube command missing %q\ncommand:\n%s", want, cmd)
		}
	}
	if strings.Contains(cmd, "deployment --all") {
		t.Errorf("command should not wait for all deployments:\n%s", cmd)
	}
}

func TestBuildServiceCommandKubeSkipsReadinessWithoutDeployment(t *testing.T) {
	s := &Step{Service: &Service{
		Type: "k8s",
		Config: `apiVersion: v1
kind: Service
metadata:
  name: web`,
		Namespace: "demo",
		Timeout:   60,
	}}

	cmd, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(cmd, `kubectl -n 'demo' apply -f "$PIPELINE_SERVICE_FILE"`) {
		t.Errorf("apply should use the configured namespace:\n%s", cmd)
	}
	for _, unwanted := range []string{"pipeline_kube_wait", "PIPELINE_KUBE_DEADLINE"} {
		if strings.Contains(cmd, unwanted) {
			t.Errorf("command without deployments should not contain %q:\n%s", unwanted, cmd)
		}
	}
}

func TestBuildServiceCommandKubeRegistryAuth(t *testing.T) {
	s := &Step{Service: &Service{
		Type: "kubernetes",
		Config: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: demo
spec:
  template:
    spec:
      containers:
        - name: web
          image: registry.example.com/app:build_1
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: worker
  namespace: demo
spec:
  template:
    spec:
      containers:
        - name: worker
          image: registry.example.com/app:build_1
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: other
  namespace: demo2
spec:
  template:
    spec:
      containers:
        - name: other
          image: registry.example.com/app:build_1
`,
		Timeout:               60,
		ImageRegistry:         "https://registry.example.com/",
		ImageRegistryUsername: "deploy",
		ImageRegistryPassword: "s3cretPass",
	}}

	cmd, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	secret := k8sImagePullSecretName(s.Service.ImageRegistry)
	patchPayload := fmt.Sprintf(`{"spec":{"template":{"spec":{"imagePullSecrets":[{"name":"%s"}]}}}}`, secret)
	for _, want := range []string{
		fmt.Sprintf(`kubectl -n 'demo' create secret docker-registry '%s' --docker-server='registry.example.com'`, secret),
		`--docker-username="$PIPELINE_SERVICE_REGISTRY_USER"`,
		`--docker-password="$PIPELINE_SERVICE_REGISTRY_PASS"`,
		`--dry-run=client -o yaml | kubectl -n 'demo' apply -f -`,
		fmt.Sprintf(`kubectl -n 'demo' patch deployment 'web' --type=strategic -p '%s'`, patchPayload),
		fmt.Sprintf(`kubectl -n 'demo' patch deployment 'worker' --type=strategic -p '%s'`, patchPayload),
		fmt.Sprintf(`kubectl -n 'demo2' patch deployment 'other' --type=strategic -p '%s'`, patchPayload),
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("kube command missing %q\ncommand:\n%s", want, cmd)
		}
	}
	if got := strings.Count(cmd, "create secret docker-registry"); got != 2 {
		t.Errorf("expected one secret create per namespace (2), got %d\ncommand:\n%s", got, cmd)
	}
	if got := strings.Count(cmd, secret); got != 5 {
		t.Errorf("expected the generated secret name in 2 create + 3 patch commands, got %d occurrences", got)
	}
	if strings.Contains(cmd, "s3cretPass") {
		t.Errorf("registry password leaked into the generated command:\n%s", cmd)
	}
}

func TestBuildServiceCommandKubeRegistryAuthNotConfigured(t *testing.T) {
	s := &Step{Service: &Service{
		Type: "kubernetes",
		Config: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  template:
    spec:
      containers:
        - name: web
          image: nginx:alpine
`,
		Timeout:               60,
		ImageRegistry:         "registry.example.com",
		ImageRegistryUsername: "deploy",
	}}

	cmd, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, unwanted := range []string{"create secret docker-registry", "patch deployment", "PIPELINE_SERVICE_REGISTRY_USER"} {
		if strings.Contains(cmd, unwanted) {
			t.Errorf("command without complete registry credentials should not contain %q:\n%s", unwanted, cmd)
		}
	}
}

// TestServiceCommand_RegistryLoginRedirectsDockerConfig guards the regression
// where the generated remote deploy command ran `docker login` without first
// redirecting DOCKER_CONFIG. On hosts whose HOME is read-only (e.g. macOS agents
// whose HOME is /root), `docker login` failed with "error saving credentials:
// mkdir /root: read-only file system". The command must redirect DOCKER_CONFIG to
// a writable temp dir (so login succeeds regardless of HOME) and symlink the
// user-level CLI plugins (~/.docker/cli-plugins, e.g. the Colima Compose plugin)
// into it, so `docker compose -f ...` stays discoverable (otherwise it fails with
// "unknown shorthand flag: 'f' in -f").
func TestServiceCommand_RegistryLoginRedirectsDockerConfig(t *testing.T) {
	types := []string{"docker-compose", "docker-swarm"}
	for _, typ := range types {
		t.Run(typ, func(t *testing.T) {
			s := &Step{Service: &Service{
				Type:                  typ,
				Name:                  "my-task",
				Config:                "services:\n  web:\n    image: nginx:alpine",
				Timeout:               60,
				ImageRegistry:         "registry.example.com",
				ImageRegistryUsername: "deploy",
				ImageRegistryPassword: "secret",
			}}

			cmd, err := s.buildServiceCommand()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			for _, want := range []string{
				`export PIPELINE_SERVICE_DOCKER_CONFIG=$(mktemp -d)`,
				`export DOCKER_CONFIG="$PIPELINE_SERVICE_DOCKER_CONFIG"`,
				"docker login",
				"--password-stdin",
				`mkdir -p "$PIPELINE_SERVICE_DOCKER_CONFIG/cli-plugins"`,
				`"$_home/.docker/cli-plugins"`,
				`ln -sf "$_p" "$PIPELINE_SERVICE_DOCKER_CONFIG/cli-plugins/$(basename "$_p")"`,
				`[ -n "$PIPELINE_SERVICE_DOCKER_CONFIG" ] && rm -rf "$PIPELINE_SERVICE_DOCKER_CONFIG"`,
			} {
				if !strings.Contains(cmd, want) {
					t.Errorf("command missing %q\ncommand:\n%s", want, cmd)
				}
			}

			if strings.Contains(cmd, "secret") {
				t.Errorf("registry password leaked into command:\n%s", cmd)
			}
		})
	}
}

// TestGeneratedServiceCommandsAreValidShell feeds the generated remote commands
// to `sh -n`: the diagnostics add multi-line shell (function definition, loops,
// command substitutions) and a quoting bug would otherwise only show up on a
// production deploy host.
func TestGeneratedServiceCommandsAreValidShell(t *testing.T) {
	shell := shPath(t)

	cases := []string{"docker-compose", "docker-swarm", "kubernetes"}
	for _, typ := range cases {
		t.Run(typ, func(t *testing.T) {
			config := "services:\n  web:\n    image: nginx:alpine"
			if typ == "kubernetes" {
				config = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: demo
spec:
  selector:
    matchLabels:
      app: web
  template:
    metadata:
      labels:
        app: web
    spec:
      containers:
        - name: web
          image: nginx:alpine
`
			}
			s := &Step{Service: &Service{
				Type:    typ,
				Name:    "my-task",
				Config:  config,
				Timeout: 60,
				// The kubernetes path also generates secret + patch + wait
				// commands; compose/swarm ignore these registry fields for
				// their own command generation paths.
				ImageRegistry:         "registry.example.com",
				ImageRegistryUsername: "deploy",
				ImageRegistryPassword: "secret",
			}}

			cmd, err := s.buildServiceCommand()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			c := exec.Command(shell, "-n")
			c.Stdin = strings.NewReader(cmd)
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("generated %s command is not valid shell: %v\n%s\ncommand:\n%s", typ, err, out, cmd)
			}
		})
	}
}

func TestKubeCommandRuntime(t *testing.T) {
	shell := shPath(t)
	dir := t.TempDir()
	callsFile := filepath.Join(dir, "kubectl.calls")
	stub := `#!/bin/sh
printf '%s\n' "$*" >> "$KUBECTL_CALLS_FILE"
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stub), 0o755); err != nil {
		t.Fatalf("failed to write kubectl stub: %v", err)
	}

	s := &Step{
		Name:   "deploy",
		Engine: "ssh://user:pass@10.0.0.2:22",
		Service: &Service{
			Type: "kubernetes",
			Name: "deploy",
			Config: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: demo
spec:
  template:
    spec:
      containers:
        - name: web
          image: registry.example.com/app:1
`,
			Timeout:               60,
			ImageRegistry:         "registry.example.com",
			ImageRegistryUsername: "deploy",
			ImageRegistryPassword: "s3cretPass",
		},
	}
	if err := s.Setup("sid"); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}
	if s.Command == "" {
		t.Fatal("expected a generated kubernetes command")
	}
	if strings.Contains(s.Command, "s3cretPass") {
		t.Errorf("registry password leaked into the generated command")
	}

	c := exec.Command(shell, "-c", s.Command)
	c.Env = append(os.Environ(),
		"PATH="+dir+":"+os.Getenv("PATH"),
		"KUBECTL_CALLS_FILE="+callsFile,
		"HOME="+dir,
	)
	for key, value := range s.Environment {
		c.Env = append(c.Env, key+"="+value)
	}
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		t.Fatalf("kube command failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "kubernetes: deployments ready") {
		t.Errorf("expected readiness success log, got:\n%s", stdout.String())
	}

	rawCalls, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatalf("failed to read kubectl stub call log: %v", err)
	}
	calls := string(rawCalls)
	secret := k8sImagePullSecretName(s.Service.ImageRegistry)
	for _, want := range []string{
		"-n demo apply -f",
		fmt.Sprintf("-n demo create secret docker-registry %s --docker-server=registry.example.com --docker-username=deploy --docker-password=s3cretPass --dry-run=client -o yaml", secret),
		fmt.Sprintf(`-n demo patch deployment web --type=strategic -p {"spec":{"template":{"spec":{"imagePullSecrets":[{"name":"%s"}]}}}}`, secret),
		"-n demo rollout status deployment/web --timeout=",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("kubectl calls missing %q\ncalls:\n%s", want, calls)
		}
	}
}

func TestKubeCommandRuntimeFailureDiagnostics(t *testing.T) {
	shell := shPath(t)
	dir := t.TempDir()
	stub := `#!/bin/sh
case "$*" in
  *"rollout status"*)
    echo "error: timed out waiting for the condition" >&2
    exit 1
    ;;
  *"get pods"*)
    echo "pod/web-abc 0/1 ImagePullBackOff"
    exit 0
    ;;
  *"get events"*)
    echo "Warning FailedPull failed to pull image"
    exit 0
    ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stub), 0o755); err != nil {
		t.Fatalf("failed to write kubectl stub: %v", err)
	}

	s := &Step{Service: &Service{
		Type: "kubernetes",
		Name: "deploy",
		Config: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: demo
spec:
  template:
    spec:
      containers:
        - name: web
          image: nginx:alpine
`,
		Timeout: 60,
	}}
	script, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	c := exec.Command(shell, "-c", script)
	c.Env = append(os.Environ(),
		"PATH="+dir+":"+os.Getenv("PATH"),
		"HOME="+dir,
	)
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	err = c.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected failure, got err=%v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if got := exitErr.ExitCode(); got != 1 {
		t.Errorf("expected exit code 1, got %d", got)
	}
	log := stdout.String() + stderr.String()
	for _, want := range []string{
		"kubernetes: deployment not ready: demo/web",
		"kubernetes: pods in namespace demo (diagnostics):",
		"pod/web-abc 0/1 ImagePullBackOff",
		"kubernetes: recent events in namespace demo (diagnostics):",
		"Warning FailedPull failed to pull image",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("failure log missing %q\nlog:\n%s", want, log)
		}
	}
}

// TestSwarmDeployFailureDumpsDiagnostics runs the generated swarm command for
// real against a stub `docker` that fails the deploy exactly like a paused
// rollout ("service update paused: update paused due to failure or early
// termination of task ..."). It asserts the observable behaviour that was
// missing in production: the step exits non-zero *and* the deployment log
// carries the task error and the container's own startup logs.
func TestSwarmDeployFailureDumpsDiagnostics(t *testing.T) {
	shell := shPath(t)

	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.log")

	// The stub is a plain /bin/sh script so no docker daemon is needed.
	stub := `#!/bin/sh
echo "$@" >> "$CALLS_FILE"
case "$1" in
  stack)
    case "$2" in
      deploy)
        case "$3" in
          --help)
            echo "Usage:  docker stack deploy [OPTIONS] STACK"
            echo "      --detach   Exit immediately instead of waiting"
            exit 0
            ;;
        esac
        echo "mw7w24xdi1d1bmw302tb5kjd9: service update paused: update paused due to failure or early termination of task wde1d192l6ssnqg9pemcziby4" >&2
        exit 1
        ;;
    esac
    ;;
  service)
    case "$2" in
      ls)
        # honour --format: the diagnostics list the stack with one call for the
        # table and another one for the service names only.
        case "$*" in
          *'--format {{.Name}}'*) echo "my-stack_web" ;;
          # docker applies the --format template, so the canned table output
          # carries the template's literal prefix too.
          *) echo "docker-swarm: service my-stack_web replicated 0/1 nginx:alpine" ;;
        esac
        ;;
      inspect)
        echo '{"State":"paused","Message":"update paused due to failure or early termination of task wde1d192l6ssnqg9pemcziby4"}'
        ;;
      ps)
        echo "wde1d192l6ssnqg9pemcziby4  my-stack_web.1  nginx:alpine  node1  Shutdown  Failed 3 seconds ago  \"No such image: registry.example.com/app:build_1\""
        ;;
      logs)
        echo "starting app ..."
        echo "FATAL: missing DATABASE_URL" >&2
        ;;
    esac
    ;;
  ps)
    echo "abc123456789"
    ;;
  inspect)
    echo "docker-swarm: container abc123456789 state=exited exit=1 oom=false err="
    ;;
  logs)
    echo "starting app ..."
    echo "FATAL: missing DATABASE_URL" >&2
    ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(stub), 0o755); err != nil {
		t.Fatalf("failed to write docker stub: %v", err)
	}

	s := &Step{Service: &Service{
		Type:    "docker-swarm",
		Name:    "my-stack",
		Config:  "services:\n  web:\n    image: nginx:alpine",
		Timeout: 60,
	}}

	script, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	c := exec.Command(shell, "-c", script)
	c.Env = append(os.Environ(),
		"PATH="+dir+":"+os.Getenv("PATH"),
		"CALLS_FILE="+callsFile,
		"HOME="+dir,
	)
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr

	err = c.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected the deploy to fail with a non-zero exit, got err=%v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if code := exitErr.ExitCode(); code != 1 {
		t.Errorf("expected exit code 1, got %d", code)
	}

	log := stdout.String() + stderr.String()
	for _, want := range []string{
		"docker-swarm: ---- failure diagnostics (stack: my-stack) ----",
		"docker-swarm: service my-stack_web replicated 0/1 nginx:alpine",
		"docker-swarm: ---- service my-stack_web ----",
		"docker-swarm: update status:",
		"docker-swarm: containers of my-stack_web on this node:",
		"docker-swarm: logs of container abc123456789 (tail 100):",
		"starting app ...",
		"FATAL: missing DATABASE_URL",
		"docker-swarm: service logs (tail 100):",
		"docker-swarm: likely failure cause:",
		"No such image: registry.example.com/app:build_1",
		"docker-swarm: ---- end of failure diagnostics ----",
		"docker-swarm: recovery: fix the cause and re-deploy",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("deploy log missing %q\nlog:\n%s", want, log)
		}
	}

	rawCalls, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatalf("failed to read stub call log: %v", err)
	}
	calls := string(rawCalls)
	for _, want := range []string{
		"stack deploy --detach=false --prune --with-registry-auth -c",
		"service inspect my-stack_web --format",
		"service ps --no-trunc my-stack_web",
		"ps -a --filter label=com.docker.swarm.service.name=my-stack_web",
		"inspect --format",
		"logs --tail 100 abc123456789",
		"service logs --tail 100 my-stack_web",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("stub was not called with %q\ncalls:\n%s", want, calls)
		}
	}

	// Evidence must be collected *after* the failed deploy, never before it.
	deployAt := strings.Index(calls, "stack deploy --detach=false")
	diagnosticsAt := strings.Index(calls, "service inspect my-stack_web")
	if deployAt < 0 || diagnosticsAt < 0 || diagnosticsAt < deployAt {
		t.Errorf("diagnostics should run after the failed deploy (deployAt=%d, diagnosticsAt=%d)\ncalls:\n%s", deployAt, diagnosticsAt, calls)
	}
}

// TestSwarmDeploySuccessStaysQuiet guards the other half: a successful deploy
// must not print diagnostics (no noise, no extra docker calls).
func TestSwarmDeploySuccessStaysQuiet(t *testing.T) {
	shell := shPath(t)

	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.log")

	stub := `#!/bin/sh
echo "$@" >> "$CALLS_FILE"
case "$1" in
  stack)
    case "$2" in
      deploy)
        case "$3" in
          --help)
            echo "Usage:  docker stack deploy [OPTIONS] STACK"
            echo "      --detach   Exit immediately instead of waiting"
            exit 0
            ;;
        esac
        echo "Creating service my-stack_web"
        exit 0
        ;;
    esac
    ;;
  service)
    case "$2" in
      ls)
        echo "my-stack_web replicated 1/1 nginx:alpine"
        ;;
      *)
        echo "unexpected call: $@" >&2
        exit 1
        ;;
    esac
    ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(stub), 0o755); err != nil {
		t.Fatalf("failed to write docker stub: %v", err)
	}

	s := &Step{Service: &Service{
		Type:    "docker-swarm",
		Name:    "my-stack",
		Config:  "services:\n  web:\n    image: nginx:alpine",
		Timeout: 60,
	}}

	script, err := s.buildServiceCommand()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	c := exec.Command(shell, "-c", script)
	c.Env = append(os.Environ(),
		"PATH="+dir+":"+os.Getenv("PATH"),
		"CALLS_FILE="+callsFile,
		"HOME="+dir,
	)
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr

	if err := c.Run(); err != nil {
		t.Fatalf("expected a successful deploy, got %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}

	log := stdout.String() + stderr.String()
	for _, unwanted := range []string{"failure diagnostics", "likely failure cause", "recovery:"} {
		if strings.Contains(log, unwanted) {
			t.Errorf("successful deploy should not print %q\nlog:\n%s", unwanted, log)
		}
	}

	rawCalls, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatalf("failed to read stub call log: %v", err)
	}
	calls := string(rawCalls)
	for _, unwanted := range []string{"service inspect", "service ps", "ps -a", "service logs", "logs --tail"} {
		if strings.Contains(calls, unwanted) {
			t.Errorf("successful deploy should not collect diagnostics (%q)\ncalls:\n%s", unwanted, calls)
		}
	}
}

// shPath returns a POSIX shell for the generated-command tests, skipping on
// platforms without one (Windows).
func shPath(t *testing.T) string {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("generated command tests need a POSIX shell")
	}

	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh not available: %s", err)
	}

	return shell
}
