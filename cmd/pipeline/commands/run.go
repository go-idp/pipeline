package commands

import (
	"context"
	"net/url"
	"os"
	"sort"
	"strings"

	"github.com/go-zoox/core-utils/fmt"
	"github.com/go-zoox/core-utils/regexp"
	"github.com/go-zoox/debug"
	"github.com/go-zoox/fetch"
	"github.com/go-zoox/fs"
	"github.com/go-zoox/logger"

	"github.com/go-idp/pipeline"
	"github.com/go-zoox/cli"
	"github.com/go-zoox/fs/type/yaml"
)

// maskURLUserinfo 只掩码 URL 里的 userinfo（可能携带密码），保留 host/path 便于排障。
func maskURLUserinfo(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.User == nil {
		return rawURL
	}

	userinfo := u.User.String()
	if userinfo == "" || !strings.Contains(rawURL, userinfo) {
		return rawURL
	}

	// 不用 u.Redacted()/url.UserPassword，避免把掩码字符转义成 %2A，日志里不好读。
	return strings.Replace(rawURL, userinfo, u.User.Username()+":***", 1)
}

func RegisterRun(app *cli.MultipleProgram) {
	app.Register("run", &cli.Command{
		Name:  "run",
		Usage: "run a pipeline",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "config",
				Aliases: []string{"c"},
				Usage:   "Specifies the configuration",
				EnvVars: []string{"PIPELINE_CONFIG"},
				// Required: true,
				Value: findConfig(),
			},
			&cli.StringFlag{
				Name:    "workdir",
				Aliases: []string{"w"},
				Usage:   "Specifies the workdir",
				EnvVars: []string{"PIPELINE_WORKDIR"},
			},
			&cli.StringFlag{
				Name:    "image",
				Aliases: []string{"i"},
				Usage:   "Specifies the image",
				EnvVars: []string{"PIPELINE_IMAGE"},
			},
			&cli.StringSliceFlag{
				Name:    "env",
				Aliases: []string{"e"},
				Usage:   "Specifies the environment, example: KEY=VALUE",
				EnvVars: []string{"ENV"},
			},
			&cli.StringSliceFlag{
				Name:    "allow-env",
				Usage:   "Specifies the allowed environment variables, example: GITHUB_CI",
				EnvVars: []string{"ALLOW_ENV"},
			},
			&cli.BoolFlag{
				Name:    "allow-all-env",
				Usage:   "Specifies the allowed all environment variables",
				EnvVars: []string{"ALLOW_ALL_ENV"},
			},
		},
		Action: func(ctx *cli.Context) error {
			fmt.Fprintf(os.Stdout, `
  _____       _______  ___    ___  _          ___         
 / ___/__    /  _/ _ \/ _ \  / _ \(_)__  ___ / (_)__  ___ 
/ (_ / _ \  _/ // // / ___/ / ___/ / _ \/ -_) / / _ \/ -_)
\___/\___/ /___/____/_/    /_/  /_/ .__/\__/_/_/_//_/\__/ 
                                 /_/                      v%s
`+"\n\n", pipeline.Version)
			config := ctx.String("config")
			if config == "" {
				return fmt.Errorf("config is required")
			}

			// support for remote config
			if ok := regexp.Match(`^https?://`, config); ok {
				url := config
				config = fs.TmpFilePath() + ".yaml"
				response, err := fetch.Get(url)
				if err != nil {
					return fmt.Errorf("failed to fetch config(url: %s): %s", url, err)
				}

				if err := fs.WriteFile(config, []byte(response.String())); err != nil {
					return fmt.Errorf("failed to write config(file: %s): %s", config, err)
				}

				if !debug.IsDebugMode() {
					defer fs.RemoveFile(config)
				} else {
					logger.Infof("load config from %s to %s", maskURLUserinfo(url), config)
				}
			}

			p := &pipeline.Pipeline{}
			if err := yaml.Read(config, p); err != nil {
				return fmt.Errorf("failed to read config(file: %s): %s", config, err)
			}

			if workdir := ctx.String("workdir"); workdir != "" {
				// pl.Workdir = workdir
				p.SetWorkdir(workdir)
			}

			if image := ctx.String("image"); image != "" {
				p.SetImage(image)
			}

			environment := map[string]string{}
			for _, key := range ctx.StringSlice("allow-env") {
				environment[key] = os.Getenv(key)
			}

			if ctx.Bool("allow-all-env") {
				for _, e := range os.Environ() {
					kv := strings.Split(e, "=")
					if len(kv) >= 1 {
						environment[kv[0]] = kv[1]
					}
				}
			}

			for _, e := range ctx.StringSlice("env") {
				kv := strings.Split(e, "=")
				if len(kv) >= 1 {
					environment[kv[0]] = kv[1]
				}
			}

			if len(environment) > 0 {
				p.SetEnvironment(environment)
			}

			if debug.IsDebugMode() {
				// 不能把整份 pipeline（含 environment 值、step.engine / registry 密码）
				// 直接打到日志里；debug 模式也只输出结构摘要与 key 名。
				envKeys := make([]string, 0, len(p.Environment))
				for key := range p.Environment {
					envKeys = append(envKeys, key)
				}
				sort.Strings(envKeys)

				logger.Debugf(
					"pipeline loaded: name=%q stages=%d environment_keys=%v",
					p.Name,
					len(p.Stages),
					envKeys,
				)
			}

			return p.Run(context.Background())
		},
	})
}

func findConfig() string {
	// @1 .pipeline.yaml
	if ok := fs.IsExist(".pipeline.yaml"); ok {
		return ".pipeline.yaml"
	}

	// @2 .go-idp/pipeline.yaml
	if ok := fs.IsExist(".go-idp/pipeline.yaml"); ok {
		return ".go-idp/pipeline.yaml"
	}

	return ""
}
