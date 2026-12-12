package step

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	stdstrings "strings"
	"time"

	"github.com/go-idp/pipeline/event"
	"github.com/go-zoox/command"
	"github.com/go-zoox/command/config"
	"github.com/go-zoox/core-utils/strings"
	"github.com/go-zoox/crypto/base64"
)

// RunConfig is the config for run
type RunConfig struct {
	// Total is the total count of the parent steps
	Total int
	// Current is the current index of the parent steps
	Current int
	// Parent is the parent name
	Parent string
}

// RunOption is the option for run
type RunOption func(cfg *RunConfig)

// Run runs the step
func (s *Step) Run(ctx context.Context, opts ...RunOption) error {
	cfg := &RunConfig{}
	for _, o := range opts {
		o(cfg)
	}

	s.logger.Infof("%s[step(%d/%d): %s] start", cfg.Parent, cfg.Current, cfg.Total, s.Name)
	if s.Timeout > 0 {
		s.logger.Infof("%s[step(%d/%d): %s] timeout: %d seconds", cfg.Parent, cfg.Current, cfg.Total, s.Name, s.Timeout)
	}
	defer s.logger.Infof("%s[step(%d/%d): %s] done", cfg.Parent, cfg.Current, cfg.Total, s.Name)

	if s.Plugin != nil {
		s.logger.Infof("%s[step(%d/%d): %s] use plugin => %s", cfg.Parent, cfg.Current, cfg.Total, s.Name, s.Plugin.Image)
	}

	if s.State == nil {
		return fmt.Errorf("you should setup before run")
	}

	// Create context with timeout for step
	var cancel context.CancelFunc
	if s.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, time.Duration(s.Timeout)*time.Second)
		defer cancel()
	}

	// the step is about to run
	s.State.Status = "running"
	s.emit("running", nil, nil)

	// Native service deploy (Go SDK) only for the local engine. A remote engine
	// (ssh / idp / docker) cannot be driven by the Go SDK, so its service step is
	// executed as a generated command routed through the engine below.
	if s.Service != nil && !s.serviceUsesCommand() {
		if err := s.runService(ctx); err != nil {
			s.State.Status = "failed"
			s.State.Error = err.Error()
			s.State.FailedAt = time.Now()
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				s.State.Error = fmt.Sprintf("step timeout after %d seconds: %s", s.Timeout, err.Error())
			}
			s.emit("failed", &s.State.FailedAt, fmt.Errorf("%s", s.State.Error))
			return fmt.Errorf("failed to deploy service: %s", err)
		}
		s.State.Status = "succeeded"
		s.State.SucceedAt = time.Now()
		s.emit("succeeded", &s.State.SucceedAt, nil)
		return nil
	}

	ccfg := &config.Config{
		Context: ctx,
		//
		Command:     s.Command,
		Environment: s.Environment,
		//
		WorkDir: s.Workdir,
		//
		Image: s.Image,
		//
		ImageRegistry:         s.ImageRegistry,
		ImageRegistryUsername: s.ImageRegistryUsername,
		ImageRegistryPassword: s.ImageRegistryPassword,
		//
		Shell: s.Shell,
		//
		Timeout: time.Duration(s.Timeout) * time.Second,
		//
		DataDirOuter: s.DataDirOuter,
		DataDirInner: s.DataDirInner,
	}

	ccfg.Engine = "host"
	if s.Image != "" {
		ccfg.Engine = "docker"
	}

	if s.ImageRegistry != "" {
		ccfg.ImageRegistry = s.ImageRegistry
	}

	if s.ImageRegistryUsername != "" {
		ccfg.ImageRegistryUsername = s.ImageRegistryUsername
	}

	if s.ImageRegistryPassword != "" {
		ccfg.ImageRegistryPassword = s.ImageRegistryPassword
	}

	if s.Engine != "" {
		ccfg.Engine = s.Engine

		//
		agentX, err := url.Parse(s.Engine)
		if err == nil {
			ccfg.Engine = agentX.Scheme

			ccfg.Server = agentX.Host
			ccfg.ClientID = agentX.User.Username()
			ccfg.ClientSecret, _ = agentX.User.Password()

			// @TODO
			switch ccfg.Engine {
			case "host":
			case "docker":
			case "ssh":
				ccfg.SSHHost = agentX.Hostname()
				ccfg.SSHPort = strings.MustToInt(agentX.Port())
				ccfg.SSHUser = ccfg.ClientID
				ccfg.SSHPass = ccfg.ClientSecret
				ccfg.SSHIsIgnoreStrictHostKeyChecking = true

				if ccfg.SSHUser == "private_key" {
					if ccfg.SSHPass == "" {
						return fmt.Errorf("private_key should be set for ssh engine, when user is private_key")
					}

					ccfg.SSHPrivateKey = base64.Decode(ccfg.SSHPass)
				}
			case "idp":
				ccfg.Server = fmt.Sprintf("ws://%s", agentX.Host)
			case "idps":
				ccfg.Server = fmt.Sprintf("wss://%s", agentX.Host)
				ccfg.Engine = "idp"
			default:
				return fmt.Errorf("unsupported engine: %s (uri: %s)", ccfg.Engine, redactEngine(s.Engine))
			}
		}
	}

	// The ssh engine runs the command inside a plain shell session. sshd only
	// accepts the environment variables listed in `AcceptEnv` (usually LANG/LC_*)
	// and go-zoox/command ignores `Setenv` errors, so a step environment never
	// reaches the remote side over ssh. Export the variables in a script and feed
	// it through stdin (`<shell> -s`) instead: it also keeps the values (registry
	// credentials) out of the remote argv. The other engines (host/docker/idp)
	// carry the environment inside their own protocol and need no workaround.
	sshScript := ""
	if sshEnvScriptNeeded(ccfg.Engine, s.Environment) {
		sshScript = buildSSHEnvScript(s.Environment, ccfg.Command)
		ccfg.Command = sshScriptCommand(ccfg.Shell)
	}

	cmd, err := command.New(ccfg)
	if err != nil {
		return fmt.Errorf("failed to create command: %s", err)
	}

	if err := cmd.SetStdout(s.stdout); err != nil {
		return fmt.Errorf("failed to set stdout: %s", err)
	}

	if err := cmd.SetStderr(s.stderr); err != nil {
		return fmt.Errorf("failed to set stderr: %s", err)
	}

	if sshScript != "" {
		if err := cmd.SetStdin(stdstrings.NewReader(sshScript)); err != nil {
			return fmt.Errorf("failed to set stdin: %s", err)
		}
	}

	if err := cmd.Run(); err != nil {
		s.State.Status = "failed"
		s.State.Error = err.Error()
		s.State.FailedAt = time.Now()
		// Check if error is due to context timeout
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			s.State.Error = fmt.Sprintf("step timeout after %d seconds: %s", s.Timeout, err.Error())
		}
		s.emit("failed", &s.State.FailedAt, fmt.Errorf("%s", s.State.Error))
		// s.State.ExitCode = cmd.Cancel()
		return fmt.Errorf("failed to run command: %s", err)
	}
	s.State.Status = "succeeded"
	s.State.SucceedAt = time.Now()
	s.emit("succeeded", &s.State.SucceedAt, nil)

	return nil
}

// emit sends a run state change event to the observer, if any.
func (s *Step) emit(status string, endedAt *time.Time, err error) {
	if s.Observe == nil {
		return
	}

	ev := event.Event{
		Level:     event.LevelStep,
		ID:        s.State.ID,
		Name:      s.Name,
		Status:    status,
		StartedAt: s.State.StartedAt,
		EndedAt:   endedAt,
	}
	if err != nil {
		ev.Error = err.Error()
	}

	s.Observe(ev)
}
