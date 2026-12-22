package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nivekalara237/localrectl/config"
)

// runWithInput runs localrectl with stdin.
func runWithInput(t *testing.T, stdin string, args ...string) result {
	t.Helper()
	return runWithReader(t, strings.NewReader(stdin), args...)
}

// runWithReader runs localrectl with stdin read from stdin.
func runWithReader(t *testing.T, stdin io.Reader, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	root := NewRootCommand()
	root.SetArgs(args)
	root.SetIn(stdin)
	root.SetOut(&out)
	root.SetErr(&errb)
	cmd, err := root.ExecuteC()
	return result{out.String(), errb.String(), cmd, err}
}

// newWhoamiServer answers GET /whoami with status: the identity of basicUsername for a 200.
func newWhoamiServer(t *testing.T, status int) *authServer {
	t.Helper()
	return newAuthServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != whoamiEndpoint {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		switch status {
		case http.StatusOK:
			if r.Header.Get("Authorization") != basicHeader {
				w.Header().Add("WWW-Authenticate", `Basic realm="Local Registry", charset="UTF-8"`)
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":"invalid or missing credentials: send Basic"}`)
				return
			}
			_, _ = io.WriteString(w, `{"method":"basic","name":"publisher","subject":"basic:publisher","scopes":["read","publish"]}`)
		case http.StatusUnauthorized:
			w.Header().Add("WWW-Authenticate", `Basic realm="Local Registry", charset="UTF-8"`)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":"invalid or missing credentials: send Basic"}`)
		case http.StatusForbidden:
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":"upload is disabled: no token configured"}`)
		default:
			w.WriteHeader(status)
		}
	})
}

// userConfig returns ~/.lr/config of the isolated home.
func userConfig(t *testing.T) string {
	t.Helper()
	path, err := config.UserConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func runLogin(t *testing.T, s *authServer, password string, args ...string) result {
	t.Helper()
	return runWithInput(t, password, append([]string{"login", "--server-url", s.URL, "--retries", "0", "-v",
		"--username", basicUsername, "--password-stdin"}, args...)...)
}

func TestLogin(t *testing.T) {
	isolate(t)
	s := newWhoamiServer(t, http.StatusOK)
	r := runLogin(t, s, basicPassword+"\r\n")
	if r.err != nil {
		t.Fatalf("login: %v\n%s", r.err, r.stderr)
	}
	path := userConfig(t)
	if want := "Logged in to " + s.URL + " as publisher (basic). Credentials saved in " + path + "\n"; r.stdout != want {
		t.Errorf("stdout = %q, want %q", r.stdout, want)
	}
	if got, _ := s.authorization("GET " + whoamiEndpoint); got != basicHeader {
		t.Errorf("/whoami received Authorization %q, want the Basic credentials", got)
	}
	checkNoSecret(t, r.stdout+r.stderr)

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(basicPassword))
	if want := "server:\n  basic:\n    username: \"publisher\"\n    password: \"" + encoded + "\"\n"; string(content) != want {
		t.Errorf("%s =\n%s\nwant\n%s", path, content, want)
	}
	if info, err := os.Stat(path); err == nil && runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", info.Mode().Perm())
	}

	// The next command reads the saved credentials.
	r = mustRun(t, "config", "-o", "json")
	var view configView
	if err := json.Unmarshal([]byte(r.stdout), &view); err != nil {
		t.Fatal(err)
	}
	if last := view.Settings[len(view.Settings)-1]; last.Name != "auth" || last.Value != "basic" {
		t.Errorf("auth = %+v, want basic", last)
	}
}

func TestLoginJSON(t *testing.T) {
	isolate(t)
	s := newWhoamiServer(t, http.StatusOK)
	r := runLogin(t, s, basicPassword, "-o", "json")
	if r.err != nil {
		t.Fatalf("login: %v", r.err)
	}
	var got loginResult
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	want := loginResult{Server: s.URL, Method: "basic", Name: "publisher", Scopes: []string{"read", "publish"}, File: userConfig(t)}
	if got.Server != want.Server || got.Method != want.Method || got.Name != want.Name ||
		got.File != want.File || strings.Join(got.Scopes, ",") != "read,publish" {
		t.Errorf("result = %+v, want %+v", got, want)
	}
}

func TestLoginKeepsTheConfigFile(t *testing.T) {
	isolate(t)
	path := userConfig(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	s := newWhoamiServer(t, http.StatusOK)
	installed := "# localrectl config file\nserver:\n  url: \"" + s.URL + "\"\n  # upload-token: \"your-token\"\nretries: 0\n"
	if err := os.WriteFile(path, []byte(installed), 0o600); err != nil {
		t.Fatal(err)
	}
	r := runWithInput(t, basicPassword, "login", "-u", basicUsername, "--password-stdin")
	if r.err != nil {
		t.Fatalf("login: %v\n%s", r.err, r.stderr)
	}
	content, _ := os.ReadFile(path)
	for _, want := range []string{"# localrectl config file", "# upload-token", "retries: 0", `username: "publisher"`} {
		if !strings.Contains(string(content), want) {
			t.Errorf("%s does not hold %q:\n%s", path, want, content)
		}
	}
}

func TestLoginRefused(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   string
	}{
		{http.StatusUnauthorized, "the username or the password is refused: invalid or missing credentials: send Basic"},
		{http.StatusForbidden, "refused by the server: upload is disabled: no token configured"},
		{http.StatusOK, "the username or the password is refused"},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			isolate(t)
			s := newWhoamiServer(t, tc.status)
			r := runLogin(t, s, "wrong")
			if r.err == nil || !strings.Contains(r.err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", r.err, tc.want)
			}
			if config.IsUsageError(r.err) {
				t.Errorf("%v is a usage error", r.err)
			}
			if _, err := os.Stat(userConfig(t)); !os.IsNotExist(err) {
				t.Errorf("refused credentials are saved: %v", err)
			}
			if strings.Contains(r.err.Error()+r.stderr, "wrong") {
				t.Errorf("the password is printed: %v\n%s", r.err, r.stderr)
			}
		})
	}
}

func TestLoginWithoutWhoami(t *testing.T) {
	isolate(t)
	s := newWhoamiServer(t, http.StatusNotFound)
	r := runLogin(t, s, basicPassword)
	if r.err == nil || !strings.Contains(r.err.Error(), "the server has no /whoami to check the credentials") {
		t.Fatalf("err = %v, want a login refused for want of /whoami", r.err)
	}
	if _, err := os.Stat(userConfig(t)); !os.IsNotExist(err) {
		t.Errorf("unchecked credentials are saved: %v", err)
	}
}

func TestLoginServerUnreachable(t *testing.T) {
	isolate(t)
	s := newWhoamiServer(t, http.StatusOK)
	s.Close()
	r := runLogin(t, s, basicPassword)
	if r.err == nil || !strings.Contains(r.err.Error(), "login to "+s.URL) {
		t.Errorf("err = %v", r.err)
	}
	if _, err := os.Stat(userConfig(t)); !os.IsNotExist(err) {
		t.Errorf("unchecked credentials are saved: %v", err)
	}
}

func TestLoginBadInput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stdin string
		args  []string
		want  string
	}{
		{"no username with stdin", "x", []string{"--password-stdin"}, "no username: give it with --username"},
		{"no terminal", "", []string{"-u", "publisher"}, "no terminal to ask the password: pipe it with --password-stdin"},
		{"no username without a terminal", "", nil, "no username"},
		{"empty password", "\n", []string{"-u", "publisher", "--password-stdin"}, "cannot be empty"},
		{"colon in the username", "x", []string{"-u", "a:b", "--password-stdin"}, "cannot hold ':'"},
		{"unknown method", "x", []string{"--method", "kerberos", "-u", "a", "--password-stdin"}, "--method kerberos: use one of basic"},
		{"password flag", "", []string{"--password", "x"}, "unknown flag: --password"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			s := newWhoamiServer(t, http.StatusOK)
			r := runWithInput(t, tc.stdin, append([]string{"login", "--server-url", s.URL}, tc.args...)...)
			if !config.IsUsageError(r.err) || !strings.Contains(r.err.Error(), tc.want) {
				t.Errorf("err = %v, want a usage error with %q", r.err, tc.want)
			}
			if _, found := s.authorization("GET " + whoamiEndpoint); found {
				t.Error("the server was asked")
			}
		})
	}
}

func TestLoginUsernameFromTheSettings(t *testing.T) {
	isolate(t)
	s := newWhoamiServer(t, http.StatusOK)
	t.Setenv("LOCAL_REGISTRY_BASIC_USERNAME", basicUsername)
	t.Setenv("LOCAL_REGISTRY_BASIC_PASSWORD", "old")
	r := runWithInput(t, basicPassword, "login", "--server-url", s.URL, "--password-stdin")
	if r.err != nil {
		t.Fatalf("login: %v", r.err)
	}
	if !strings.Contains(r.stderr, "a variable wins over the saved credentials") || !strings.Contains(r.stderr, "LOCAL_REGISTRY_BASIC_PASSWORD") {
		t.Errorf("no warning about the variables:\n%s", r.stderr)
	}
}

func TestLoginWarnsAnotherConfigFile(t *testing.T) {
	isolate(t)
	s := newWhoamiServer(t, http.StatusOK)
	other := writeConfig(t, "retries: 0\n", 0o600)
	r := runWithInput(t, basicPassword, "login", "--config", other, "--server-url", s.URL, "-u", basicUsername, "--password-stdin")
	if r.err != nil {
		t.Fatalf("login: %v", r.err)
	}
	if !strings.Contains(r.stderr, "another config file is read first") {
		t.Errorf("no warning about %s:\n%s", other, r.stderr)
	}
}

func TestLoginInClear(t *testing.T) {
	isolate(t)
	r := runWithInput(t, basicPassword, "login", "--server-url", "http://registry.invalid", "--timeout", "5", "-u", basicUsername, "--password-stdin")
	if r.err == nil {
		t.Fatal("login succeeded without a server")
	}
	if strings.Count(r.stderr, "the credentials are sent in clear") != 1 {
		t.Errorf("want one warning:\n%s", r.stderr)
	}
}

func TestLogout(t *testing.T) {
	isolate(t)
	path := userConfig(t)

	r := mustRun(t, "logout")
	if r.stdout != "No credentials saved in "+path+"\n" {
		t.Errorf("stdout = %q", r.stdout)
	}

	if err := config.SetServerSection(path, "basic", []config.Setting{{Key: "username", Value: "u"}, {Key: "password", Value: "cA=="}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte("retries: 0\n"), mustRead(t, path)...), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOCAL_REGISTRY_BASIC_PASSWORD", "x")
	t.Setenv("LOCAL_REGISTRY_BASIC_USERNAME", "u")
	r = mustRun(t, "logout", "-o", "json")
	var got logoutResult
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || !got.Removed || got.File != path {
		t.Errorf("result = %+v, %v", got, err)
	}
	if content := string(mustRead(t, path)); strings.Contains(content, "basic") || !strings.Contains(content, "retries: 0") {
		t.Errorf("%s =\n%s", path, content)
	}
	if !strings.Contains(r.stderr, "a variable still gives credentials") {
		t.Errorf("no warning about the variables:\n%s", r.stderr)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// fakeTerminal makes the next login see a terminal: stdin holds lines, and the password typed
// without echo is password, or passwordErr.
func fakeTerminal(t *testing.T, lines, password string, passwordErr error) *os.File {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, lines); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	t.Cleanup(func() { _ = reader.Close() })

	savedIsTerminal, savedReadPassword := isTerminalDescriptor, readTerminalPassword
	isTerminalDescriptor = func(int) bool { return true }
	readTerminalPassword = func(int) ([]byte, error) { return []byte(password), passwordErr }
	t.Cleanup(func() { isTerminalDescriptor, readTerminalPassword = savedIsTerminal, savedReadPassword })
	return reader
}

func TestLoginFromTheTerminal(t *testing.T) {
	isolate(t)
	s := newWhoamiServer(t, http.StatusOK)
	stdin := fakeTerminal(t, " "+basicUsername+" \n", basicPassword, nil)
	r := runWithReader(t, stdin, "login", "--server-url", s.URL, "--retries", "0")
	if r.err != nil {
		t.Fatalf("login: %v\n%s", r.err, r.stderr)
	}
	if !strings.Contains(r.stderr, "Username: ") || !strings.Contains(r.stderr, "Password: ") {
		t.Errorf("no prompt:\n%s", r.stderr)
	}
	if got, _ := s.authorization("GET " + whoamiEndpoint); got != basicHeader {
		t.Errorf("/whoami received Authorization %q, want the Basic credentials", got)
	}
	checkNoSecret(t, r.stdout+r.stderr)
}

func TestLoginTerminalErrors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		closed      bool
		passwordErr error
		args        []string
		want        string
	}{
		{"password unreadable", false, errors.New("no tty"), []string{"-u", basicUsername}, "read the password: no tty"},
		{"username unreadable", true, nil, nil, "file already closed"},
		{"stdin unreadable", true, nil, []string{"-u", basicUsername, "--password-stdin"}, "read the password from stdin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			s := newWhoamiServer(t, http.StatusOK)
			stdin := fakeTerminal(t, "", basicPassword, tc.passwordErr)
			if tc.closed {
				_ = stdin.Close()
			}
			r := runWithReader(t, stdin, append([]string{"login", "--server-url", s.URL}, tc.args...)...)
			if r.err == nil || !strings.Contains(r.err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", r.err, tc.want)
			}
			if _, found := s.authorization("GET " + whoamiEndpoint); found {
				t.Error("the server was asked")
			}
		})
	}
}

func TestLoginUnknownIdentity(t *testing.T) {
	isolate(t)
	s := newAuthServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
	r := runLogin(t, s, basicPassword)
	if r.err == nil || !strings.Contains(r.err.Error(), "does not say who the credentials are") {
		t.Errorf("err = %v", r.err)
	}
	if _, err := os.Stat(userConfig(t)); !os.IsNotExist(err) {
		t.Errorf("unchecked credentials are saved: %v", err)
	}
}

// blockConfigDirectory makes ~/.lr a file, so that ~/.lr/config can be neither read nor written.
func blockConfigDirectory(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Dir(userConfig(t)), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoginCannotSave(t *testing.T) {
	isolate(t)
	blockConfigDirectory(t)
	s := newWhoamiServer(t, http.StatusOK)
	r := runLogin(t, s, basicPassword)
	if r.err == nil || !strings.Contains(r.err.Error(), "save the credentials in "+userConfig(t)) {
		t.Errorf("err = %v", r.err)
	}
}

func TestLogoutCannotRemove(t *testing.T) {
	isolate(t)
	blockConfigDirectory(t)
	r := run(t, "logout")
	if r.err == nil || !strings.Contains(r.err.Error(), "remove the credentials from "+userConfig(t)) {
		t.Errorf("err = %v", r.err)
	}
}

func TestLogoutText(t *testing.T) {
	isolate(t)
	path := userConfig(t)
	if err := config.SetServerSection(path, "basic", []config.Setting{{Key: "username", Value: "u"}, {Key: "password", Value: "cA=="}}); err != nil {
		t.Fatal(err)
	}
	if r := mustRun(t, "logout"); r.stdout != "Credentials removed from "+path+"\n" {
		t.Errorf("stdout = %q", r.stdout)
	}
}

func TestLoginWithoutHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the home directory does not come from HOME")
	}
	isolate(t)
	t.Setenv("HOME", "")
	discard := slog.New(slog.DiscardHandler)
	input := loginInput{flags: loginFlags{method: "basic", username: basicUsername, passwordStdin: true},
		cfg: &config.Config{}, in: strings.NewReader(basicPassword), prompt: io.Discard}
	if _, err := login(t.Context(), input, discard); err == nil {
		t.Error("login without a home succeeded")
	}
	if _, err := logout(discard); err == nil {
		t.Error("logout without a home succeeded")
	}
}

func TestLoginWithoutRoot(t *testing.T) {
	cmd := newLoginCommand()
	cmd.SetArgs(nil)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "not loaded") {
		t.Errorf("Execute() = %v, want a 'not loaded' error", err)
	}
}

func TestSameFile(t *testing.T) {
	dir := t.TempDir()
	if !sameFile(filepath.Join(dir, "missing"), filepath.Join(dir, "sub", "..", "missing")) {
		t.Error("the same missing path is not the same file")
	}
	if sameFile(filepath.Join(dir, "a"), filepath.Join(dir, "b")) {
		t.Error("two missing paths are the same file")
	}
}
