package step

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// serviceUsesCommand reports whether this service step must be executed as a
// generated shell command routed through the configured engine (remote engine),
// instead of a native Go SDK deploy (local engine).
//
// Rule: an empty engine, or a `host` engine, executes the Go SDK locally;
// any other scheme (ssh / idp / docker / unknown) runs the command over the
// engine, reusing the pipeline's engine transport (including SSH auth). The Go
// SDK cannot drive a remote engine because `client.FromEnv` / docker's SSH
// connhelper do not accept an inline-password `ssh://` engine URI.
func (s *Step) serviceUsesCommand() bool {
	if s.Service == nil || s.Engine == "" {
		return false
	}
	return engineScheme(s.Engine) != "host"
}

// engineScheme extracts the scheme of an engine URI, falling back to the raw
// string when it is not a valid URL (e.g. "host", "docker").
func engineScheme(engine string) string {
	u, err := url.Parse(engine)
	if err != nil || u.Scheme == "" {
		return engine
	}
	return u.Scheme
}

// buildServiceCommand generates the shell command that executes this service on
// the remote engine host. For docker-compose / docker-swarm, `${VAR}` references
// in `config` are left intact and interpolated by the remote CLI. Kubernetes
// manifests are expanded from the step environment during Setup because kubectl
// does not interpolate `${VAR}`.
func (s *Step) buildServiceCommand() (string, error) {
	switch s.Service.Type {
	case ServiceTypeDockerCompose:
		return s.buildComposeCommand(), nil
	case ServiceTypeDockerSwarm:
		return s.buildSwarmCommand(), nil
	case ServiceTypeKubernetes, "k8s":
		return s.buildKubeCommand()
	default:
		return "", fmt.Errorf("unsupported service type %s", s.Service.Type)
	}
}

const (
	// serviceConfigFile is the env var holding the path of the temp config file.
	serviceConfigFile = "PIPELINE_SERVICE_FILE"
	// serviceDockerConfig is the env var holding the path of a temp Docker
	// config dir. It redirects DOCKER_CONFIG so that `docker login` never writes
	// credentials under a read-only HOME (e.g. macOS agents whose HOME is /root),
	// while user-level CLI plugins (~/.docker/cli-plugins, e.g. Compose) are
	// symlinked into it so they stay discoverable.
	serviceDockerConfig = "PIPELINE_SERVICE_DOCKER_CONFIG"
	// serviceHeredoc is the quoted-heredoc delimiter used to write config.
	// Quoting prevents the local shell from interpolating `${VAR}`/`$`/`;`.
	serviceHeredoc = "PIPELINE_SERVICE_EOF"
)

// writeServiceConfig returns a shell snippet that writes config verbatim to a
// temp file via a quoted heredoc. The local shell does not interpolate `${VAR}`:
// compose/swarm CLIs do, while kubernetes manifests are expanded in Setup.
func writeServiceConfig(config string) string {
	return fmt.Sprintf(`cat > "$%s" <<'%s'
%s
%s`, serviceConfigFile, serviceHeredoc, config, serviceHeredoc)
}

// registryLogin returns a shell snippet that logs into the registry using env
// vars (PIPELINE_SERVICE_REGISTRY / _USER / _PASS), so credentials never appear
// in the command string. It is a no-op when no registry is configured.
//
// It redirects DOCKER_CONFIG to a writable temp dir so `docker login` succeeds
// even when the pipeline's HOME is not writable (e.g. a macOS agent whose HOME is
// /root, which is read-only). Redirecting DOCKER_CONFIG alone would hide the
// user-level CLI plugins (~/.docker/cli-plugins), so the Compose plugin (Colima /
// Homebrew) is symlinked into the temp config dir's cli-plugins — otherwise
// `docker compose -f ...` would fail with "unknown shorthand flag: 'f' in -f".
// The plugin lives in the docker user's home, which may differ from $HOME, so
// both $HOME and the macOS console user's home are probed.
func registryLogin() string {
	return `if [ -n "$PIPELINE_SERVICE_REGISTRY" ]; then
  export PIPELINE_SERVICE_DOCKER_CONFIG=$(mktemp -d)
  export DOCKER_CONFIG="$PIPELINE_SERVICE_DOCKER_CONFIG"
  mkdir -p "$PIPELINE_SERVICE_DOCKER_CONFIG/cli-plugins"
  _plugin_home="${HOME:-}"
  _console_user=""
  if [ "$(uname -s)" = "Darwin" ]; then
    _console_user="$(stat -f '%Su' /dev/console 2>/dev/null || true)"
  fi
  for _home in "$_plugin_home" "/Users/$_console_user"; do
    if [ -n "$_home" ] && [ "$_home" != "/Users/" ] && [ -d "$_home/.docker/cli-plugins" ]; then
      for _p in "$_home/.docker/cli-plugins"/*; do
        [ -e "$_p" ] || continue
        ln -sf "$_p" "$PIPELINE_SERVICE_DOCKER_CONFIG/cli-plugins/$(basename "$_p")"
      done
    fi
  done
  echo "$PIPELINE_SERVICE_REGISTRY_PASS" | docker login -u "$PIPELINE_SERVICE_REGISTRY_USER" --password-stdin "$PIPELINE_SERVICE_REGISTRY"
fi`
}

// pathBootstrap returns a shell snippet that prepends the common Homebrew bin
// dirs to PATH when <bin> is not already resolvable. On macOS, docker / kubectl
// are installed via Homebrew (Apple Silicon: /opt/homebrew/bin, Intel:
// /usr/local/bin), which is not on the default PATH of a non-login /bin/sh, so
// the generated command would otherwise fail with "<bin>: command not found"
// (exit 127). It is a no-op when the binary is already on PATH, so it is safe on
// Linux hosts too.
func pathBootstrap(bin string) string {
	return fmt.Sprintf(`if ! command -v %s >/dev/null 2>&1; then
  for _bin in /opt/homebrew/bin /usr/local/bin; do
    if [ -x "$_bin/%s" ]; then
      export PATH="$_bin:$PATH"
      break
    fi
  done
fi`, bin, bin)
}

// dockerHostDiscovery returns a shell snippet that points DOCKER_HOST at the
// running docker daemon and, when the pipeline's HOME is not writable (e.g. a
// macOS agent running with HOME=/root), switches HOME to the docker user's home.
//
// On macOS the daemon socket is not at /var/run/docker.sock (the Linux default);
// Docker Desktop / OrbStack / Colima place it under the user's home:
// ~/.docker/run/docker.sock, ~/.orbstack/run/docker.sock, or
// ~/.colima/<profile>/docker.sock. Without DOCKER_HOST the docker CLI falls back
// to the default context (unix:///var/run/docker.sock) and fails on macOS with
// "failed to connect to the docker API at unix:///var/run/docker.sock ...
// no such file or directory".
//
// The docker user's home is derived from a found socket (e.g. /Users/<u>/.colima/
// ...), so HOME is set to it even when the pipeline runs as a different user and
// the console login user differs from the docker user. With a writable HOME at the
// docker user's home, `docker login` writes to ~/.docker and the Compose plugin in
// ~/.docker/cli-plugins is discovered directly (no DOCKER_CONFIG redirect needed).
func dockerHostDiscovery() string {
	return `if [ -z "$DOCKER_HOST" ]; then
  _docker_home="${HOME:-}"
  _console_user=""
  if [ "$(uname -s)" = "Darwin" ]; then
    _console_user="$(stat -f '%Su' /dev/console 2>/dev/null || true)"
  fi
  for _home in "$_docker_home" "/Users/$_console_user" /Users/*; do
    if [ -n "$_home" ] && [ "$_home" != "/Users/" ] && [ -d "$_home" ]; then
      for _sock in "$_home/.docker/run/docker.sock" "$_home/.orbstack/run/docker.sock" "$_home/.colima/default/docker.sock" "$_home/.colima"/*/docker.sock; do
        if [ -S "$_sock" ]; then
          export DOCKER_HOST="unix://$_sock"
          # Derive the docker user's home from the socket path and, if the current
          # HOME is not writable (e.g. /root), switch to it so docker login /
          # plugin discovery / the socket all work under one home.
          if [ ! -w "${HOME:-/}" ]; then
            case "$_sock" in
              /Users/*) _u="${_sock#/Users/}"; export HOME="/Users/${_u%%/*}" ;;
            esac
          fi
          break 2
        fi
      done
    fi
  done
  if [ -z "$DOCKER_HOST" ] && [ -S /var/run/docker.sock ]; then
    export DOCKER_HOST="unix:///var/run/docker.sock"
  fi
fi`
}

// head returns the common prologue: fail-fast + PATH bootstrap + temp file.
func (s *Step) head() []string {
	return []string{
		"set -e",
		pathBootstrap("docker"),
		dockerHostDiscovery(),
		fmt.Sprintf("export %s=$(mktemp)", serviceConfigFile),
		// PIPELINE_SERVICE_DOCKER_CONFIG is only set when a registry is configured
		// (see registryLogin); clean it up when present, otherwise skip.
		fmt.Sprintf(`trap 'rm -f "$%s"; [ -n "$%s" ] && rm -rf "$%s"' EXIT`, serviceConfigFile, serviceDockerConfig, serviceDockerConfig),
	}
}

// composeUp returns a shell snippet that runs `docker compose up` (Compose v2,
// preferred) and falls back to `docker-compose` (v1) when the v2 plugin is not
// installed. When neither is available it fails with a helpful message pointing
// to install guidance. Compose v2 supports `--wait`/`--wait-timeout`; the v1
// standalone binary only supports a detached `up -d`.
func composeUp(project string, timeout int64) string {
	return fmt.Sprintf(`if docker compose version >/dev/null 2>&1; then
  docker compose -f "$%s" -p '%s' up -d --wait --wait-timeout %d
elif command -v docker-compose >/dev/null 2>&1; then
  echo "pipeline: 'docker compose' (Compose v2) not found, falling back to 'docker-compose' (v1)"
  docker-compose -f "$%s" -p '%s' up -d
else
  echo "pipeline: neither 'docker compose' (Compose v2) nor 'docker-compose' (v1) is available on this host." >&2
  echo "  Please confirm your docker version and install Docker Compose v2:" >&2
  echo "    macOS (Homebrew):      brew install docker-compose" >&2
  echo "    Ubuntu/Debian:         sudo apt-get install docker-compose-plugin   (old: sudo apt install docker-compose)" >&2
  echo "    Docker Desktop:        enable the Compose integration" >&2
  exit 1
fi`, serviceConfigFile, project, timeout, serviceConfigFile, project)
}

func (s *Step) buildComposeCommand() string {
	return strings.Join(append(s.head(),
		writeServiceConfig(s.Service.Config),
		registryLogin(),
		composeUp(s.Service.Name, s.Service.Timeout),
	), "\n")
}

func (s *Step) buildSwarmCommand() string {
	return strings.Join(append(s.head(),
		writeServiceConfig(s.Service.Config),
		registryLogin(),
		swarmDeploy(s.Service.Name, s.Service.Timeout),
	), "\n")
}

// swarmFailureDiagnostics returns a shell function (defined once, called at every
// docker-swarm failure point) that dumps why the stack did not come up:
//
//  1. the stack's services and their replica counts;
//  2. each service's UpdateStatus (the daemon-side "update paused/failed" reason);
//  3. the service's tasks — `docker service ps` lists the failed history too
//     (replaced tasks show up indented, and the ERROR column carries the cause,
//     e.g. "No such image: ..." / "no suitable node ...");
//  4. the task containers on this node: state / exit code / OOMKilled / State.Error
//     followed by their own stdout+stderr (`docker logs --tail 100`) — this is where
//     an application that dies while starting prints the real error;
//  5. the service logs (`docker service logs --tail 100`), the only source that
//     also covers tasks scheduled on other nodes;
//  6. one "likely failure cause" summary line.
//
// Every diagnostic command is best-effort (`|| true`): collecting evidence must
// never turn into a second failure. The local container dump runs before the
// (potentially slow, cross-node) service logs dump so the most useful evidence is
// already printed even if that one drags until the step timeout.
func swarmFailureDiagnostics() string {
	return `pipeline_swarm_failure_diagnostics() {
  PIPELINE_STACK="$1"
  echo "docker-swarm: ---- failure diagnostics (stack: $PIPELINE_STACK) ----"
  docker service ls --filter "label=com.docker.stack.namespace=$PIPELINE_STACK" --format 'docker-swarm: service {{.Name}} {{.Mode}} {{.Replicas}} {{.Image}}' || true
  PIPELINE_CAUSE=""
  for PIPELINE_SVC in $(docker service ls --filter "label=com.docker.stack.namespace=$PIPELINE_STACK" --format '{{.Name}}' 2>/dev/null); do
    echo "docker-swarm: ---- service $PIPELINE_SVC ----"
    echo "docker-swarm: update status:"
    docker service inspect "$PIPELINE_SVC" --format 'docker-swarm: {{json .UpdateStatus}}' || true
    echo "docker-swarm: tasks (failed history included):"
    docker service ps --no-trunc "$PIPELINE_SVC" 2>&1 || true
    echo "docker-swarm: containers of $PIPELINE_SVC on this node:"
    for PIPELINE_CID in $(docker ps -a --filter "label=com.docker.swarm.service.name=$PIPELINE_SVC" --format '{{.ID}}' 2>/dev/null); do
      docker inspect --format 'docker-swarm: container {{.Id}} state={{.State.Status}} exit={{.State.ExitCode}} oom={{.State.OOMKilled}} err={{.State.Error}}' "$PIPELINE_CID" || true
      echo "docker-swarm: logs of container $PIPELINE_CID (tail 100):"
      docker logs --tail 100 "$PIPELINE_CID" 2>&1 || true
    done
    echo "docker-swarm: service logs (tail 100):"
    docker service logs --tail 100 "$PIPELINE_SVC" 2>&1 || true
    if [ -z "$PIPELINE_CAUSE" ]; then
      PIPELINE_CAUSE=$(docker service ps --no-trunc --format '{{.Error}}' "$PIPELINE_SVC" 2>/dev/null | grep -v '^[[:space:]]*$' | head -1 | tr -d '\r' | cut -c1-300 || true)
    fi
  done
  if [ -n "$PIPELINE_CAUSE" ]; then
    echo "docker-swarm: likely failure cause: $PIPELINE_CAUSE"
  fi
  echo "docker-swarm: ---- end of failure diagnostics ----"
}`
}

// swarmDiagnosticsCall is how the generated command invokes the diagnostics
// function; the stack name is passed explicitly so the function has no hidden
// dependency on the caller's shell variables.
func swarmDiagnosticsCall(stack string) string {
	return fmt.Sprintf("pipeline_swarm_failure_diagnostics '%s'", stack)
}

// swarmDeploy deploys the swarm stack, preferring `docker stack deploy
// --detach=false` (which waits for the stack services to converge itself) when
// the executing host's docker CLI supports it. The `--detach` flag for
// `docker stack deploy` was added in Docker Engine 26.0.0; older CLIs must fall
// back to a detached deploy plus a replica convergence poll. Support is probed
// with `docker stack deploy --help` rather than a hard-coded version string, so
// any docker whose CLI lacks the flag is handled correctly (e.g. 20.10.x).
//
// Both deploy paths fail fast with the collected diagnostics: `docker stack
// deploy --detach=false` returns non-zero when the rollout pauses (a task failed
// or terminated early — the CLI prints "service update paused: ..."), which is
// exactly the case where the log used to say nothing but "exit status 1".
func swarmDeploy(stack string, timeout int64) string {
	body := `__DIAGNOSTICS__
if docker stack deploy --help 2>/dev/null | grep -q -- '--detach'; then
  echo "docker-swarm: deploy stack '__STACK__' with --detach=false (docker stack deploy supports --detach)"
  if ! docker stack deploy --detach=false --prune --with-registry-auth -c "$PIPELINE_SERVICE_FILE" '__STACK__'; then
    echo "docker-swarm: deploy failed, collecting failure diagnostics ..."
    __DIAGNOSTICS_CALL__
    echo "docker-swarm: recovery: fix the cause and re-deploy, or roll back with 'docker service update --rollback <stack>_<service>'"
    exit 1
  fi
else
  echo "docker-swarm: docker stack deploy does not support --detach, fall back to detached deploy + readiness poll"
  if ! docker stack deploy --prune --with-registry-auth -c "$PIPELINE_SERVICE_FILE" '__STACK__'; then
    echo "docker-swarm: deploy failed, collecting failure diagnostics ..."
    __DIAGNOSTICS_CALL__
    echo "docker-swarm: recovery: fix the cause and re-deploy, or roll back with 'docker service update --rollback <stack>_<service>'"
    exit 1
  fi
__READINESS__
fi`
	return strings.NewReplacer(
		"__DIAGNOSTICS__", swarmFailureDiagnostics(),
		"__DIAGNOSTICS_CALL__", swarmDiagnosticsCall(stack),
		"__STACK__", stack,
		"__READINESS__", swarmReadiness(stack, timeout),
	).Replace(body)
}

// swarmReadiness polls the stack services' replica convergence, mirroring the
// SDK's `swarmServicesReady`: every service must have running >= desired.
func swarmReadiness(stack string, timeout int64) string {
	body := `PIPELINE_STACK='__STACK__'
PIPELINE_DEADLINE=$(( $(date +%s) + __TIMEOUT__ ))
PIPELINE_READY=0
while [ "$PIPELINE_READY" -eq 0 ]; do
  PIPELINE_SERVICES=$(docker service ls --filter "label=com.docker.stack.namespace=$PIPELINE_STACK" --format '{{.Replicas}}' 2>/dev/null || true)
  PIPELINE_READY=1
  if [ -z "$PIPELINE_SERVICES" ]; then
    PIPELINE_READY=0
  fi
  for REPLICAS in $PIPELINE_SERVICES; do
    RUNNING=${REPLICAS%%/*}
    DESIRED=${REPLICAS##*/}
    if [ "$RUNNING" -lt "$DESIRED" ]; then
      PIPELINE_READY=0
    fi
  done
  if [ "$PIPELINE_READY" -eq 1 ]; then
    echo "docker-swarm: stack ready"
    break
  fi
  if [ "$(date +%s)" -ge "$PIPELINE_DEADLINE" ]; then
    echo "docker-swarm: startup timeout" >&2
    pipeline_swarm_failure_diagnostics '__STACK__'
    exit 1
  fi
  sleep 6
done`
	return strings.NewReplacer(
		"__STACK__", stack,
		"__TIMEOUT__", fmt.Sprintf("%d", timeout),
	).Replace(body)
}

func (s *Step) buildKubeCommand() (string, error) {
	objects, err := decodeK8sManifests(s.Service.Config)
	if err != nil {
		return "", err
	}
	deployments := k8sDeploymentsFromObjects(objects, s.Service.Namespace)

	parts := s.head()
	parts = append(parts, writeServiceConfig(s.Service.Config))
	if s.Service.Kubeconfig != "" {
		parts = append(parts, fmt.Sprintf(`export KUBECONFIG="%s"`, s.Service.Kubeconfig))
	}
	parts = append(parts, pathBootstrap("kubectl"))

	namespace := strings.TrimSpace(s.Service.Namespace)
	if namespace != "" {
		parts = append(parts, fmt.Sprintf(`kubectl -n %s apply -f "$%s"`, shellSingleQuote(namespace), serviceConfigFile))
	} else {
		parts = append(parts, fmt.Sprintf(`kubectl apply -f "$%s"`, serviceConfigFile))
	}

	if k8sRegistryAuthConfigured(s.Service) {
		secretName := k8sImagePullSecretName(s.Service.ImageRegistry)
		registryHost := normalizeRegistryHost(s.Service.ImageRegistry)
		for _, namespace := range kubeDeploymentNamespaces(deployments) {
			parts = append(parts, kubeCreateRegistrySecretCommand(namespace, secretName, registryHost))
		}
		for _, deployment := range deployments {
			parts = append(parts, kubePatchImagePullSecretCommand(deployment, secretName))
		}
	}

	if readiness := kubeReadiness(deployments, s.Service.Timeout); readiness != "" {
		parts = append(parts, readiness)
	}

	return strings.Join(parts, "\n"), nil
}

// kubeDeploymentNamespaces returns the unique namespaces of the deployments.
// An empty namespace means "use the current kubeconfig context".
func kubeDeploymentNamespaces(deployments []k8sDeployment) []string {
	seen := map[string]struct{}{}
	namespaces := make([]string, 0, len(deployments))
	for _, deployment := range deployments {
		if _, ok := seen[deployment.Namespace]; ok {
			continue
		}
		seen[deployment.Namespace] = struct{}{}
		namespaces = append(namespaces, deployment.Namespace)
	}
	sort.Strings(namespaces)
	return namespaces
}

func kubectlNamespaceFlag(namespace string) string {
	if namespace == "" {
		return ""
	}
	return "-n " + shellSingleQuote(namespace) + " "
}

// kubeCreateRegistrySecretCommand creates or updates the docker-registry Secret
// from the registry credential environment variables. Credentials never appear
// in the generated command text.
func kubeCreateRegistrySecretCommand(namespace, secretName, registryHost string) string {
	ns := kubectlNamespaceFlag(namespace)
	return fmt.Sprintf(
		`kubectl %screate secret docker-registry %s --docker-server=%s --docker-username="$PIPELINE_SERVICE_REGISTRY_USER" --docker-password="$PIPELINE_SERVICE_REGISTRY_PASS" --dry-run=client -o yaml | kubectl %sapply -f -`,
		ns,
		shellSingleQuote(secretName),
		shellSingleQuote(registryHost),
		ns,
	)
}

// kubePatchImagePullSecretCommand adds the registry Secret to a Deployment's
// pod template imagePullSecrets using a strategic merge patch (the list merges
// by name, so existing imagePullSecrets are preserved).
func kubePatchImagePullSecretCommand(deployment k8sDeployment, secretName string) string {
	payload, err := json.Marshal(map[string]any{
		"spec": map[string]any{
			"template": map[string]any{
				"spec": map[string]any{
					"imagePullSecrets": []map[string]any{
						{"name": secretName},
					},
				},
			},
		},
	})
	if err != nil {
		// Only plain strings are involved; this is unreachable in practice.
		panic(err)
	}
	return fmt.Sprintf(
		`kubectl %spatch deployment %s --type=strategic -p %s`,
		kubectlNamespaceFlag(deployment.Namespace),
		shellSingleQuote(deployment.Name),
		shellSingleQuote(string(payload)),
	)
}

// kubeReadiness waits for the Deployments applied by this step, each in its own
// namespace, mirroring the SDK's per-Deployment readiness check. It never waits
// for unrelated Deployments in the namespace. The deadline is shared across all
// waits; each rollout status receives the remaining time.
func kubeReadiness(deployments []k8sDeployment, timeout int64) string {
	if len(deployments) == 0 {
		return ""
	}
	if timeout <= 0 {
		timeout = 120
	}

	var b strings.Builder
	fmt.Fprintf(&b, "PIPELINE_KUBE_DEADLINE=$(( $(date +%%s) + %d ))\n", timeout)
	b.WriteString(`pipeline_kube_diagnostics() {
  if [ -n "$1" ]; then
    echo "kubernetes: pods in namespace $1 (diagnostics):"
    kubectl -n "$1" get pods -o wide 2>&1 || true
    echo "kubernetes: recent events in namespace $1 (diagnostics):"
    kubectl -n "$1" get events --sort-by=.lastTimestamp 2>&1 | tail -n 50 || true
  else
    echo "kubernetes: pods (current namespace, diagnostics):"
    kubectl get pods -o wide 2>&1 || true
    echo "kubernetes: recent events (current namespace, diagnostics):"
    kubectl get events --sort-by=.lastTimestamp 2>&1 | tail -n 50 || true
  fi
}
pipeline_kube_wait() {
  _ns="$1"
  _name="$2"
  _remaining=$(( PIPELINE_KUBE_DEADLINE - $(date +%s) ))
  if [ "$_remaining" -le 0 ]; then
    echo "kubernetes: deployment startup timeout, not ready: ${_ns}${_ns:+/}${_name}" >&2
    pipeline_kube_diagnostics "$_ns"
    return 1
  fi
  if [ -n "$_ns" ]; then
    if ! kubectl -n "$_ns" rollout status "deployment/$_name" --timeout="${_remaining}s"; then
      echo "kubernetes: deployment not ready: $_ns/$_name" >&2
      pipeline_kube_diagnostics "$_ns"
      return 1
    fi
  else
    if ! kubectl rollout status "deployment/$_name" --timeout="${_remaining}s"; then
      echo "kubernetes: deployment not ready: $_name" >&2
      pipeline_kube_diagnostics "$_ns"
      return 1
    fi
  fi
}
`)
	for _, deployment := range deployments {
		fmt.Fprintf(&b, "pipeline_kube_wait %s %s\n", shellSingleQuote(deployment.Namespace), shellSingleQuote(deployment.Name))
	}
	b.WriteString(`echo "kubernetes: deployments ready"`)
	return b.String()
}
