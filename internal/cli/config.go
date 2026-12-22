package cli

import (
	"errors"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/nivekalara237/localrectl/config"
	"github.com/nivekalara237/localrectl/internal/logging"
	"github.com/spf13/cobra"
)

const configHelp = `
Configuration file (--config, YAML): the same names as the flags.
Use absolute paths: relative ones are resolved from the working directory.

  server:
    url: https://registry.example.com
    upload-token: "98797......52245"   # quoted: digits only would be read as a number
    ca-file: /etc/local-registry/ca-root.cert
    basic:                             # wins over upload-token when both are set
      username: publisher
      password: "cGFzc3dvcmQ="         # base64 of the password (localrectl login writes it); in clear in LOCAL_REGISTRY_BASIC_PASSWORD
`

func noArgs(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return config.Usage(fmt.Errorf("unexpected argument %q for %q", args[0], cmd.CommandPath()))
	}
	return nil
}
func withArgs(countArgs int) func(cmd *cobra.Command, args []string) error {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) != countArgs {
			return config.Usage(fmt.Errorf("the command %s waits exactly %d arg(s)", cmd.CommandPath(), countArgs))
		}
		return nil
	}
}

func newConfigCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:         "config",
		Annotations: map[string]string{sendsNoCredentials: "true"},
		Short:       "Print the effective configuration and where each value comes from",
		Long: `Resolve the configuration exactly as 'serve' would (flags, environment, configuration
file, defaults), validate it, and print each setting with its source. The upload token and
the password are never printed. The last line, auth, is the authentication method sent to the
server: basic, token, or none.
` + configHelp,
		Example: `  localrectl config --config ~/.lr/config.yaml
  LOCAL_REGISTRY_CA_FILE=./root.cert local-registry config`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := config.From(cmd.Context())
			if cfg == nil {
				return errors.New("the configuration is not loaded: run this command from the root command")
			}
			view := newConfigView(cfg)
			return logging.From(cmd.Context()).Result(view, view.printText)
		},
	}

	return cmd
}

// maskToken keeps at most the first 7 characters, and none of a short token.
func maskToken(t string) string {
	if t == "" {
		return ""
	}
	if len(t) < 14 {
		return "*****"
	}
	return t[:7] + "*****"
}

// maskPassword hides the whole password: even its length stays secret.
func maskPassword(password string) string {
	if password == "" {
		return ""
	}
	return "*****"
}

// setting is one line of 'localrectl config'. A nil Value is a setting with no value.
type setting struct {
	Name   string `json:"name"`
	Value  any    `json:"value"`
	Source string `json:"source"`
}

type configView struct {
	Settings []setting `json:"settings"`
}

func newConfigView(cfg *config.Config) configView {
	values := map[string]any{
		"server.url":          cfg.Server.BaseUrl,
		"server.upload-token": maskToken(cfg.Server.UploadToken),
		"server.ca-file":      cfg.Server.CaFile,

		"server.basic.username": cfg.Server.Basic.Username,
		"server.basic.password": maskPassword(cfg.Server.Basic.Password),
		"output":                cfg.Output,
		"retries":               cfg.Retries,
		"timeout":               cfg.Timeout,
		"no-color":              cfg.NoColor,
		"verbose":               cfg.Verbose,
		"quiet":                 cfg.Quiet,
		"exit-code":             cfg.ExitCode,

		"transfer.upload-session-threshold-mb":  cfg.Transfer.UploadSessionThresholdMB,
		"transfer.download-ranges-threshold-mb": cfg.Transfer.DownloadRangesThresholdMB,
	}
	view := configView{Settings: []setting{{"config", orNil(cfg.File()), cfg.Source("config")}}}
	for _, k := range config.Keys {
		val := values[k]
		if s, ok := val.(string); ok {
			val = orNil(s)
		}
		view.Settings = append(view.Settings, setting{k, val, cfg.Source(k)})
	}
	authMethod := "none"
	if method := cfg.Auth(); method != nil {
		authMethod = method.Name()
	}
	view.Settings = append(view.Settings, setting{"auth", authMethod, "derived"})
	return view
}

func orNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (c configView) printText(w io.Writer) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SETTING\tVALUE\tSOURCE")
	for _, s := range c.Settings {
		val := "-"
		if s.Value != nil {
			val = fmt.Sprint(s.Value)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", s.Name, val, s.Source)
	}
	return tw.Flush()
}
