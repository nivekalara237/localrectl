package cli

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/nivekalara237/localrectl/config"
	"github.com/nivekalara237/localrectl/internal/auth"
	"github.com/nivekalara237/localrectl/internal/httpclient"
	"github.com/nivekalara237/localrectl/internal/logging"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// whoamiEndpoint answers who the credentials of a request are: it always needs them.
const whoamiEndpoint = "/whoami"

// isTerminalDescriptor and readTerminalPassword reach the terminal: tests replace them.
var (
	isTerminalDescriptor = term.IsTerminal
	readTerminalPassword = term.ReadPassword
)

// loginFlags are the flags of 'localrectl login'.
type loginFlags struct {
	method        string
	username      string
	passwordStdin bool
}

// loginInput is where login reads the credentials: the flags, the settings, stdin or the
// terminal, and where it asks for them.
type loginInput struct {
	flags  loginFlags
	cfg    *config.Config
	in     io.Reader
	prompt io.Writer
}

// loginMethod is an authentication method that login saves. A new method of the server (jwt,
// oidc, ldap) is one more loginMethod.
type loginMethod struct {
	// name is the value of --method, and the section server.<name> of the config file.
	name string
	// ask reads the credentials, and returns the method to check them with and the settings to
	// save.
	ask func(input loginInput) (auth.Method, []config.Setting, error)
}

// loginMethods are the methods of --method, the default first.
var loginMethods = []loginMethod{
	{name: "basic", ask: askBasic},
}

// loginSections are the sections of the config file that login writes and logout removes.
func loginSections() []string {
	sections := make([]string, 0, len(loginMethods))
	for _, method := range loginMethods {
		sections = append(sections, method.name)
	}
	return sections
}

// findLoginMethod returns the login method called name.
func findLoginMethod(name string) (loginMethod, error) {
	for _, method := range loginMethods {
		if method.name == name {
			return method, nil
		}
	}
	return loginMethod{}, config.Usage(fmt.Errorf("--method %s: use one of %s", name, strings.Join(loginSections(), ", ")))
}

// whoami is the answer of GET /whoami: never a secret.
type whoami struct {
	Method  string   `json:"method"`
	Name    string   `json:"name"`
	Subject string   `json:"subject"`
	Scopes  []string `json:"scopes,omitempty"`
}

// loginResult is the output of 'localrectl login'.
type loginResult struct {
	Server string   `json:"server"`
	Method string   `json:"method"`
	Name   string   `json:"name"`
	Scopes []string `json:"scopes,omitempty"`
	File   string   `json:"file"`
}

func (r loginResult) printText(w io.Writer) error {
	_, err := fmt.Fprintf(w, "Logged in to %s as %s (%s). Credentials saved in %s\n", r.Server, r.Name, r.Method, r.File)
	return err
}

func newLoginCommand() *cobra.Command {
	var flags loginFlags
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Check credentials with the server, then save them in ~/.lr/config",
		Long: `Ask for a username and a password, check them with the server (GET /whoami), then save them
in ~/.lr/config, in mode 600, the password encoded in base64: the next commands send them,
reads included. Other settings and comments of the file are kept. Base64 only keeps the
password from being read at a glance: the mode 600 of the file is what protects it.

The password is read without echo from the terminal, or from stdin with --password-stdin, for
a CI job. It is never a flag: other users would see it with ps.

Only credentials the server accepts are saved: refused ones, or a server without /whoami that
cannot check them, save nothing. LOCAL_REGISTRY_BASIC_USERNAME and LOCAL_REGISTRY_BASIC_PASSWORD win
over the saved credentials, as does another config file found first: login warns about them.`,
		Example: `  localrectl login --username publisher
  printf '%s' "$REGISTRY_PASSWORD" | localrectl login --username publisher --password-stdin`,
		Args:        noArgs,
		Annotations: map[string]string{sendsNoCredentials: "true"},
		RunE: func(cmd *cobra.Command, _ []string) (err error) {
			finish := interruptible(cmd)
			defer finish(&err)
			cfg := config.From(cmd.Context())
			if cfg == nil {
				return errors.New("the configuration is not loaded")
			}
			p := logging.From(cmd.Context())
			input := loginInput{flags: flags, cfg: cfg, in: cmd.InOrStdin(), prompt: cmd.ErrOrStderr()}
			result, err := login(cmd.Context(), input, p.Logger())
			if err != nil {
				return err
			}
			return p.Result(result, result.printText)
		},
	}
	cmd.Flags().StringVar(&flags.method, "method", loginMethods[0].name, "Authentication method: "+strings.Join(loginSections(), ", "))
	cmd.Flags().StringVarP(&flags.username, "username", "u", "", "Username (default: server.basic.username, else asked)")
	cmd.Flags().BoolVar(&flags.passwordStdin, "password-stdin", false, "Read the password from stdin")
	return cmd
}

func newLogoutCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Remove the credentials saved by login from ~/.lr/config",
		Long: `Remove the credentials saved by 'localrectl login' from ~/.lr/config, and keep the other
settings. The upload token and the LOCAL_REGISTRY_* variables are left as they are.`,
		Args:        noArgs,
		Annotations: map[string]string{sendsNoCredentials: "true"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			p := logging.From(cmd.Context())
			result, err := logout(p.Logger())
			if err != nil {
				return err
			}
			return p.Result(result, result.printText)
		},
	}
}

// login reads the credentials of the method of --method, checks them with GET /whoami, and
// saves them in ~/.lr/config only when the server accepts them.
func login(ctx context.Context, input loginInput, log *slog.Logger) (*loginResult, error) {
	method, err := findLoginMethod(input.flags.method)
	if err != nil {
		return nil, err
	}
	credentials, settings, err := method.ask(input)
	if err != nil {
		return nil, err
	}
	path, err := config.UserConfigFile()
	if err != nil {
		return nil, err
	}

	if sendsCredentialsInClear(input.cfg.Server.BaseUrl) {
		log.WarnContext(ctx, "the credentials are sent in clear: server.url is not https", "url", input.cfg.Server.BaseUrl)
	}
	identity, err := checkCredentials(ctx, input.cfg, credentials)
	if err != nil {
		return nil, fmt.Errorf("login to %s: %w", input.cfg.Server.BaseUrl, err)
	}
	if err := config.SetServerSection(path, method.name, settings); err != nil {
		return nil, fmt.Errorf("save the credentials in %s: %w", path, err)
	}
	warnLoginOverridden(ctx, input.cfg, path, log)
	return &loginResult{Server: input.cfg.Server.BaseUrl, Method: identity.Method, Name: identity.Name,
		Scopes: identity.Scopes, File: path}, nil
}

// askBasic reads a username and a password: the username from --username, the settings or the
// terminal; the password from stdin with --password-stdin, else from the terminal, without echo.
// The password is saved as the base64 of its UTF-8 bytes, as the config file reads it.
func askBasic(input loginInput) (auth.Method, []config.Setting, error) {
	username := input.flags.username
	if username == "" {
		username = input.cfg.Server.Basic.Username
	}
	terminal, isTerminal := terminalOf(input.in)

	if username == "" {
		if input.flags.passwordStdin || !isTerminal {
			return nil, nil, config.Usage(errors.New("no username: give it with --username"))
		}
		_, _ = fmt.Fprint(input.prompt, "Username: ")
		line, err := bufio.NewReader(input.in).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, nil, err
		}
		username = strings.TrimSpace(line)
	}

	var password string
	switch {
	case input.flags.passwordStdin:
		content, err := io.ReadAll(io.LimitReader(input.in, 64<<10))
		if err != nil {
			return nil, nil, fmt.Errorf("read the password from stdin: %w", err)
		}
		password = strings.TrimSuffix(strings.TrimSuffix(string(content), "\n"), "\r")
	case isTerminal:
		_, _ = fmt.Fprint(input.prompt, "Password: ")
		content, err := readTerminalPassword(terminal)
		_, _ = fmt.Fprintln(input.prompt)
		if err != nil {
			return nil, nil, fmt.Errorf("read the password: %w", err)
		}
		password = string(content)
	default:
		return nil, nil, config.Usage(errors.New("no terminal to ask the password: pipe it with --password-stdin"))
	}

	if username == "" || password == "" {
		return nil, nil, config.Usage(errors.New("the username and the password cannot be empty"))
	}
	if err := auth.CheckBasic(username, password); err != nil {
		return nil, nil, config.Usage(err)
	}
	return auth.Basic{Username: username, Password: password},
		[]config.Setting{{Key: "username", Value: username}, {Key: "password", Value: base64.StdEncoding.EncodeToString([]byte(password))}}, nil
}

// terminalOf returns the file descriptor of in, and whether it is a terminal.
func terminalOf(in io.Reader) (int, bool) {
	file, ok := in.(*os.File)
	if !ok {
		return 0, false
	}
	descriptor := int(file.Fd())
	return descriptor, isTerminalDescriptor(descriptor)
}

// checkCredentials asks the server who credentials are, with GET /whoami. A server without
// /whoami cannot check them: an error, so that nothing unchecked is saved.
func checkCredentials(ctx context.Context, cfg *config.Config, credentials auth.Method) (*whoami, error) {
	resp, err := cfg.HttpClientFor(credentials).Get(ctx, whoamiEndpoint, &httpclient.RequestOptions{NoRetry: true})
	if err != nil {
		if clientErr, ok := errors.AsType[*httpclient.ClientError](err); ok && clientErr.Message != "" {
			err = errors.New(clientErr.Message)
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("the server has no %s to check the credentials: update it to a version that has one; nothing is saved", whoamiEndpoint)
	case !httpclient.IsSuccess(resp):
		return nil, serverRefusal(resp, credentials)
	}
	var identity whoami
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&identity); err != nil || identity.Name == "" {
		return nil, fmt.Errorf("the answer of %s does not say who the credentials are", whoamiEndpoint)
	}
	return &identity, nil
}

// warnLoginOverridden warns when the credentials saved in path will not be used: a variable or
// another config file wins over them.
func warnLoginOverridden(ctx context.Context, cfg *config.Config, path string, log *slog.Logger) {
	for _, variable := range []string{"LOCAL_REGISTRY_BASIC_USERNAME", "LOCAL_REGISTRY_BASIC_PASSWORD"} {
		if os.Getenv(variable) != "" {
			log.WarnContext(ctx, "a variable wins over the saved credentials", "variable", variable)
		}
	}
	if cfg.File() != "" && !sameFile(cfg.File(), path) {
		log.WarnContext(ctx, "another config file is read first: the saved credentials are not used while it is",
			"read", cfg.File(), "saved", path)
	}
}

// sameFile tells whether the paths name the same file.
func sameFile(first, second string) bool {
	firstInfo, firstErr := os.Stat(first)
	secondInfo, secondErr := os.Stat(second)
	if firstErr != nil || secondErr != nil {
		return filepath.Clean(first) == filepath.Clean(second)
	}
	return os.SameFile(firstInfo, secondInfo)
}

// logoutResult is the output of 'localrectl logout'.
type logoutResult struct {
	File    string `json:"file"`
	Removed bool   `json:"removed"`
}

func (r logoutResult) printText(w io.Writer) error {
	if !r.Removed {
		_, err := fmt.Fprintf(w, "No credentials saved in %s\n", r.File)
		return err
	}
	_, err := fmt.Fprintf(w, "Credentials removed from %s\n", r.File)
	return err
}

// logout removes the sections of the login methods from ~/.lr/config.
func logout(log *slog.Logger) (*logoutResult, error) {
	path, err := config.UserConfigFile()
	if err != nil {
		return nil, err
	}
	removed, err := config.DeleteServerSections(path, loginSections()...)
	if err != nil {
		return nil, fmt.Errorf("remove the credentials from %s: %w", path, err)
	}
	for _, variable := range []string{"LOCAL_REGISTRY_BASIC_USERNAME", "LOCAL_REGISTRY_BASIC_PASSWORD"} {
		if os.Getenv(variable) != "" {
			log.Warn("a variable still gives credentials", "variable", variable)
		}
	}
	return &logoutResult{File: path, Removed: removed}, nil
}
