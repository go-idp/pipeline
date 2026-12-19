package step

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestStepSetup_Defaults(t *testing.T) {
	s := &Step{
		Name:    "s",
		Command: "echo hi",
	}

	if err := s.Setup("sid"); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}

	if s.State == nil {
		t.Fatalf("state is nil")
	}
	if s.State.ID != "sid" {
		t.Fatalf("state id mismatch: got %q", s.State.ID)
	}
	if s.State.Status != "pending" {
		t.Fatalf("state status mismatch: got %q", s.State.Status)
	}
	if s.State.StartedAt.IsZero() {
		t.Fatalf("started_at is zero")
	}

	if s.Environment == nil {
		t.Fatalf("environment should be initialized")
	}
	if s.Timeout != 86400 {
		t.Fatalf("default timeout mismatch: got %d want %d", s.Timeout, 86400)
	}
}

func TestStepSetup_LanguageAndPluginConflict(t *testing.T) {
	s := &Step{
		Name:    "s",
		Command: "echo hi",
		Language: &Language{
			Name:    "node",
			Version: "20",
		},
		Plugin: &Plugin{
			Image: "alpine:3",
		},
	}

	if err := s.Setup("sid"); err == nil {
		t.Fatalf("expected error when language and plugin are both set")
	}
}

func TestStepSetup_PluginSettingsEnvInjection(t *testing.T) {
	originCommand := "echo hello"
	s := &Step{
		Name:    "s",
		Command: originCommand,
		Environment: map[string]string{
			"ENV": "x",
		},
		Plugin: &Plugin{
			Image:                 "plugin:image",
			Settings:              map[string]string{"key": "value", "from_env": "${ENV}"},
			inheritEnv:            true,
			Entrypoint:            "",
			ImageRegistry:         "reg",
			ImageRegistryUsername: "u",
			ImageRegistryPassword: "p",
		},
	}

	if err := s.Setup("sid"); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}

	if s.Image != "plugin:image" {
		t.Fatalf("image should be plugin image: got %q", s.Image)
	}
	if s.Plugin.Entrypoint != "/pipeline/plugin/run" {
		t.Fatalf("plugin entrypoint default mismatch: got %q", s.Plugin.Entrypoint)
	}
	if s.Environment == nil {
		t.Fatalf("environment is nil")
	}
	if got := s.Environment["ENV"]; got != "x" {
		t.Fatalf("expected inherited ENV=x, got %q", got)
	}
	if got := s.Environment["PIPELINE_PLUGIN_COMMAND"]; got != base64.StdEncoding.EncodeToString([]byte(originCommand)) {
		t.Fatalf("PIPELINE_PLUGIN_COMMAND mismatch: got %q", got)
	}
	if got := s.Environment["PIPELINE_PLUGIN_SETTINGS_KEY"]; got != "value" {
		t.Fatalf("PIPELINE_PLUGIN_SETTINGS_KEY mismatch: got %q", got)
	}
	if got := s.Environment["PIPELINE_PLUGIN_SETTINGS_FROM_ENV"]; got != "x" {
		t.Fatalf("PIPELINE_PLUGIN_SETTINGS_FROM_ENV mismatch: got %q", got)
	}
}

func TestStepSetup_K8sConfigExpandsVariables(t *testing.T) {
	manifest := `apiVersion: apps/v1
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
          image: ${EUNOMIA_BUILD_ARTIFACTS_0}
          env:
            - name: APP_ENV
              value: ${APP_ENV}
            - name: UNKNOWN
              value: ${UNKNOWN_VAR}
`
	s := &Step{
		Name: "deploy",
		Service: &Service{
			Type:    "k8s",
			Name:    "deploy",
			Config:  manifest,
			Timeout: 60,
		},
		Environment: map[string]string{
			"EUNOMIA_BUILD_ARTIFACTS_0": "registry.example.com/app:build_1_2",
			"APP_ENV":                   "staging",
		},
	}

	if err := s.Setup("sid"); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}

	for _, want := range []string{
		"image: registry.example.com/app:build_1_2",
		"value: staging",
		"value: ${UNKNOWN_VAR}",
	} {
		if !strings.Contains(s.Service.Config, want) {
			t.Errorf("expanded manifest missing %q\nmanifest:\n%s", want, s.Service.Config)
		}
	}
	if strings.Contains(s.Service.Config, "${EUNOMIA_BUILD_ARTIFACTS_0}") {
		t.Errorf("defined variable was not expanded:\n%s", s.Service.Config)
	}
}

func TestStepSetup_K8sCommandUsesExpandedManifest(t *testing.T) {
	manifest := `apiVersion: apps/v1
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
          image: ${EUNOMIA_BUILD_ARTIFACTS_0}
`
	s := &Step{
		Name:   "deploy",
		Engine: "ssh://user:pass@10.0.0.2:22",
		Service: &Service{
			Type:    "kubernetes",
			Name:    "deploy",
			Config:  manifest,
			Timeout: 60,
		},
		Environment: map[string]string{
			"EUNOMIA_BUILD_ARTIFACTS_0": "registry.example.com/app:build_1_2",
		},
	}

	if err := s.Setup("sid"); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}
	if !strings.Contains(s.Command, "image: registry.example.com/app:build_1_2") {
		t.Errorf("remote kube command does not contain the expanded manifest:\n%s", s.Command)
	}
	if strings.Contains(s.Command, "${EUNOMIA_BUILD_ARTIFACTS_0}") {
		t.Errorf("remote kube command still contains an unexpanded variable:\n%s", s.Command)
	}
}

func TestStepSetup_ComposeConfigIsNotExpandedBySetup(t *testing.T) {
	config := "services:\n  web:\n    image: ${IMG}\n"
	s := &Step{
		Name: "deploy",
		Service: &Service{
			Type:    "docker-compose",
			Name:    "stack-x",
			Config:  config,
			Timeout: 60,
		},
		Environment: map[string]string{"IMG": "nginx:alpine"},
	}

	if err := s.Setup("sid"); err != nil {
		t.Fatalf("Setup() error: %v", err)
	}
	if s.Service.Config != config {
		t.Errorf("compose config should be interpolated by compose, not Setup:\ngot:\n%s\nwant:\n%s", s.Service.Config, config)
	}
}
