package cli

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/nivekalara237/localrectl/config"
	"github.com/nivekalara237/localrectl/internal/logging"
	"github.com/spf13/cobra"
)

func NewRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:           "localrectl",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return nil
		},
		// The Printer is stored even when the configuration is refused, so that main prints the
		// error in the format asked for.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			var notes logging.Notes
			cfg, err := config.LoadConfig(cmd.Flags(), &notes)

			p := logging.NewPrinter(cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg.OutputOptions())
			ctx := logging.With(cmd.Context(), p)
			if err == nil {
				ctx = config.With(ctx, cfg)
			}
			cmd.SetContext(ctx)
			notes.Flush(p.Logger())
			if err == nil {
				warnCredentialsInClear(cmd, cfg, p)
			}
			return err
		},
	}
	// Only a flag error points to --help: the whole usage would hide the error, and break -o json.
	root.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		return config.Usage(fmt.Errorf("%w (see '%s --help')", err, c.CommandPath()))
	})

	root.AddCommand(
		newVersionCommand(),
		newConfigCommand(),
		newPingCommand(),
		newValidateProductCommand(),
		newVersionsCommand(),
		newProductReleaseCommand(),
		newProductsCommand(),
		newProductPublishCommand(),
		newProductDownloaderCommand(),
		newLoginCommand(),
		newLogoutCommand(),
	)

	config.AddFlags(root.PersistentFlags())
	logging.AddArgs(root.PersistentFlags())
	logging.AddLogArgs(root.PersistentFlags())

	return root
}

// sendsNoCredentials is the annotation of the commands that send no credentials to the server.
const sendsNoCredentials = "sends-no-credentials"

// warnCredentialsInClear warns when the credentials of cfg go over plain http to another
// machine, unless cmd sends none.
func warnCredentialsInClear(cmd *cobra.Command, cfg *config.Config, p *logging.Printer) {
	method := cfg.Auth()
	if method == nil || cmd.Annotations[sendsNoCredentials] != "" || !sendsCredentialsInClear(cfg.Server.BaseUrl) {
		return
	}
	p.Logger().Warn("the credentials are sent in clear: server.url is not https",
		"url", cfg.Server.BaseUrl, "method", method.Name())
}

// ExitCode is the exit code of the process for err, the error of cmd run by ExecuteC: 0 without
// an error, 2 for a usage error, 130 after Ctrl+C or SIGTERM, else the exit-code setting. A configuration that failed to
// load has no setting: 1.
func ExitCode(cmd *cobra.Command, err error) int {
	if err == nil {
		return 0
	}
	if config.IsUsageError(err) {
		return 2
	}
	if errors.Is(err, errInterrupted) {
		return interruptedExitCode
	}
	if cmd != nil {
		if cfg := config.From(cmd.Context()); cfg != nil {
			return cfg.ExitCode
		}
	}
	return 1
}

// errInterrupted is the error of a command stopped by Ctrl+C or SIGTERM.
var errInterrupted = errors.New("interrupted")

// interruptedExitCode is the exit code of a shell for a process stopped by SIGINT.
const interruptedExitCode = 130

// interruptible makes Ctrl+C or SIGTERM cancel the context of cmd, so the command returns and
// its deferred cleanup runs. Once caught, the signals get their default action back: a second
// Ctrl+C stops the command at once. The returned finish, deferred with the error of the
// command, turns that error into errInterrupted when a signal stopped the command.
func interruptible(cmd *cobra.Command) (finish func(err *error)) {
	parent := cmd.Context()
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	cmd.SetContext(ctx)
	return func(err *error) {
		if *err != nil && ctx.Err() != nil && parent.Err() == nil {
			*err = errInterrupted
		}
		stop()
	}
}
