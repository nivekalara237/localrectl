package cli

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nivekalara237/localrectl/config"
	"github.com/nivekalara237/localrectl/internal/auth"
)

const (
	basicUsername = "publisher"
	basicPassword = "pa:ss-wörd"
)

// basicHeader is the Authorization header of basicUsername and basicPassword.
var basicHeader = "Basic " + base64.StdEncoding.EncodeToString([]byte(basicUsername+":"+basicPassword))

// authServer answers with handler, and keeps the Authorization header of each request.
type authServer struct {
	*httptest.Server
	mu             sync.Mutex
	authorizations map[string]string
}

func newAuthServer(t *testing.T, handler http.HandlerFunc) *authServer {
	t.Helper()
	s := &authServer{authorizations: map[string]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		s.mu.Lock()
		s.authorizations[r.Method+" "+r.URL.Path] = r.Header.Get("Authorization")
		s.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// authorization returns the Authorization header of the request "METHOD path".
func (s *authServer) authorization(request string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, found := s.authorizations[request]
	return value, found
}

// setBasic sets the username and password of the Basic authentication in the environment.
func setBasic(t *testing.T) {
	t.Helper()
	t.Setenv("LOCAL_REGISTRY_BASIC_USERNAME", basicUsername)
	t.Setenv("LOCAL_REGISTRY_BASIC_PASSWORD", basicPassword)
}

// checkNoSecret fails when output holds the password, its Basic header, or the token.
func checkNoSecret(t *testing.T, output string) {
	t.Helper()
	encodedPassword := base64.StdEncoding.EncodeToString([]byte(basicPassword))
	for _, secret := range []string{basicPassword, encodedPassword, strings.TrimPrefix(basicHeader, "Basic "), token} {
		if strings.Contains(output, secret) {
			t.Errorf("the output holds a secret:\n%s", output)
		}
	}
}

func TestReadsSendTheCredentials(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T)
		want  string
	}{
		{"none", func(*testing.T) {}, ""},
		{"token", func(t *testing.T) { t.Setenv("LOCAL_REGISTRY_UPLOAD_TOKEN", token) }, "Bearer " + token},
		{"basic", setBasic, basicHeader},
		{"basic wins over the token", func(t *testing.T) {
			t.Setenv("LOCAL_REGISTRY_UPLOAD_TOKEN", token)
			setBasic(t)
		}, basicHeader},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			tc.setup(t)
			s := newAuthServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, productIndex) })
			r := run(t, "versions", "--server-url", s.URL, "--retries", "0", "-v", "bb-vcs-plugin")
			if r.err != nil {
				t.Fatalf("versions: %v\n%s", r.err, r.stderr)
			}
			if got, _ := s.authorization("GET /bb-vcs-plugin/index"); got != tc.want {
				t.Errorf("Authorization = %q, want %q", got, tc.want)
			}
			checkNoSecret(t, r.stdout+r.stderr)
		})
	}
}

func TestReadUnauthorized(t *testing.T) {
	for _, tc := range []struct {
		name       string
		setup      func(t *testing.T)
		challenges []string
		want       string
	}{
		{"nothing sent, Basic asked", func(*testing.T) {}, []string{`Basic realm="Local Registry", charset="UTF-8"`, "Bearer"},
			"the server asks for a username and a password: run 'localrectl login'"},
		{"nothing sent, Bearer asked", func(*testing.T) {}, []string{"Bearer"},
			"the server asks for the upload token: set LOCAL_REGISTRY_UPLOAD_TOKEN"},
		{"nothing sent, nothing asked", func(*testing.T) {}, nil,
			"the server asks for the upload token"},
		{"basic refused", setBasic, []string{`basic realm="Local Registry"`},
			"the username or the password is refused"},
		{"basic sent, Bearer only", setBasic, []string{"Bearer"},
			"the server does not accept a username and a password"},
		{"token refused", func(t *testing.T) { t.Setenv("LOCAL_REGISTRY_UPLOAD_TOKEN", token) }, []string{"Bearer"},
			"the upload token is missing or invalid"},
		{"token sent, Basic only", func(t *testing.T) { t.Setenv("LOCAL_REGISTRY_UPLOAD_TOKEN", token) }, []string{"Basic"},
			"the server does not accept the upload token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			tc.setup(t)
			s := newAuthServer(t, func(w http.ResponseWriter, _ *http.Request) {
				for _, challenge := range tc.challenges {
					w.Header().Add("WWW-Authenticate", challenge)
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":"invalid or missing credentials"}`)
			})
			r := run(t, "versions", "--server-url", s.URL, "--retries", "0", "-v", "bb-vcs-plugin")
			if r.err == nil {
				t.Fatal("versions succeeded on a 401")
			}
			msg := r.err.Error()
			if !strings.Contains(msg, tc.want) || !strings.Contains(msg, "401") || !strings.Contains(msg, "invalid or missing credentials") {
				t.Errorf("error %q does not hold %q, the status and the message of the server", msg, tc.want)
			}
			if config.IsUsageError(r.err) {
				t.Errorf("%v is a usage error", r.err)
			}
			checkNoSecret(t, msg+r.stdout+r.stderr)
		})
	}
}

func TestReadRefusalOtherStatuses(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader("{}"))}
	if err := readRefusal(resp, auth.Basic{Username: "u", Password: "p"}); err != nil {
		t.Errorf("readRefusal(403) = %v, want nil: the caller explains it", err)
	}
}

func TestPublishWithBasic(t *testing.T) {
	isolate(t)
	setBasic(t)
	s := newAuthServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == productSchemaPath:
			_, _ = io.WriteString(w, productSchema)
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut:
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{}`)
		default:
			_, _ = io.WriteString(w, `{"product":"billing","version":"1.2.0","files":["a.txt"]}`)
		}
	})
	root, productCard := publishDir(t)
	r := run(t, "publish", "billing", "--server-url", s.URL, "--root", root, "--product-file", productCard, "--version", "1.2.0", "-v")
	if r.err != nil {
		t.Fatalf("publish: %v\n%s", r.err, r.stderr)
	}
	for _, request := range []string{
		"GET /billing/releases/1.2.0",
		"PUT /billing/artifacts/1.2.0/files/a.txt",
		"POST /billing/artifacts/1.2.0/publish",
	} {
		if got, found := s.authorization(request); !found || got != basicHeader {
			t.Errorf("%s: Authorization %q (sent: %v), want the Basic credentials", request, got, found)
		}
	}
	checkNoSecret(t, r.stdout+r.stderr)
}

func TestCredentialsInClearWarning(t *testing.T) {
	const warning = "the credentials are sent in clear"
	isolate(t)
	setBasic(t)

	r := run(t, "versions", "--server-url", "http://registry.invalid", "--retries", "0", "--timeout", "5", "p")
	if !strings.Contains(r.stderr, warning) {
		t.Errorf("no warning for credentials over http:\n%s", r.stderr)
	}
	if r := mustRun(t, "config", "--server-url", "http://registry.invalid"); strings.Contains(r.stderr, warning) {
		t.Errorf("config sends nothing, but warned:\n%s", r.stderr)
	}
	t.Setenv("LOCAL_REGISTRY_BASIC_USERNAME", "")
	t.Setenv("LOCAL_REGISTRY_BASIC_PASSWORD", "")
	if r := run(t, "versions", "--server-url", "http://registry.invalid", "--retries", "0", "--timeout", "5", "p"); strings.Contains(r.stderr, warning) {
		t.Errorf("no credentials, but warned:\n%s", r.stderr)
	}
}

func TestBasicUsernameWithoutPassword(t *testing.T) {
	isolate(t)
	r := run(t, "versions", "--server-basic-username", basicUsername, "p")
	if !config.IsUsageError(r.err) || !strings.Contains(r.err.Error(), "without server.basic.password") {
		t.Errorf("err = %v, want a usage error", r.err)
	}
	if r := run(t, "versions", "--server-basic-password", "x", "p"); !config.IsUsageError(r.err) {
		t.Errorf("--server-basic-password: err = %v, want an unknown flag", r.err)
	}
}

func TestServerMessageWithoutJSON(t *testing.T) {
	resp := &http.Response{Status: "401 Unauthorized", Body: io.NopCloser(strings.NewReader("<html>no</html>"))}
	if got := serverMessage(resp); got != "401 Unauthorized" {
		t.Errorf("serverMessage() = %q, want the status", got)
	}
}
