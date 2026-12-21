package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/nivekalara237/localrectl/internal/auth"
)

// errNoCredentials is the error of a command that must authenticate, run without credentials.
var errNoCredentials = errors.New("no credentials: set a username and a password (localrectl login, or " +
	"LOCAL_REGISTRY_BASIC_USERNAME and LOCAL_REGISTRY_BASIC_PASSWORD), or the upload token (LOCAL_REGISTRY_UPLOAD_TOKEN)")

// requireCredentials returns errNoCredentials when method is nil.
func requireCredentials(method auth.Method) error {
	if method == nil {
		return errNoCredentials
	}
	return nil
}

// serverMessage returns the {"error": "..."} message of a refused request, or its status.
func serverMessage(resp *http.Response) string {
	var body struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body); err == nil && body.Error != "" {
		return body.Error
	}
	return resp.Status
}

// askedSchemes returns the lowercase schemes of the WWW-Authenticate headers of resp, such as
// "basic" and "bearer".
func askedSchemes(resp *http.Response) []string {
	var schemes []string
	for _, challenge := range resp.Header.Values("WWW-Authenticate") {
		scheme, _, _ := strings.Cut(strings.TrimSpace(challenge), " ")
		if scheme != "" {
			schemes = append(schemes, strings.ToLower(scheme))
		}
	}
	return schemes
}

// unauthorized explains a 401 answer: what the server asks for (its WWW-Authenticate headers),
// and what was sent with method, nil when nothing was. It never holds a secret.
func unauthorized(resp *http.Response, method auth.Method) error {
	message := serverMessage(resp)
	schemes := askedSchemes(resp)
	asksBasic, asksBearer := false, len(schemes) == 0
	for _, scheme := range schemes {
		asksBasic = asksBasic || scheme == "basic"
		asksBearer = asksBearer || scheme == "bearer"
	}

	switch {
	case method == nil && asksBasic:
		return fmt.Errorf("the server asks for a username and a password: run 'localrectl login', or set "+
			"LOCAL_REGISTRY_BASIC_USERNAME and LOCAL_REGISTRY_BASIC_PASSWORD: %s", message)
	case method == nil:
		return fmt.Errorf("the server asks for the upload token: set LOCAL_REGISTRY_UPLOAD_TOKEN: %s", message)
	case method.Name() == "basic" && !asksBasic:
		return fmt.Errorf("the server does not accept a username and a password: set the upload token "+
			"(LOCAL_REGISTRY_UPLOAD_TOKEN), and leave server.basic out: %s", message)
	case method.Name() == "basic":
		return fmt.Errorf("the username or the password is refused: %s", message)
	case !asksBearer:
		return fmt.Errorf("the server does not accept the upload token: run 'localrectl login', or set "+
			"LOCAL_REGISTRY_BASIC_USERNAME and LOCAL_REGISTRY_BASIC_PASSWORD: %s", message)
	}
	return fmt.Errorf("the upload token is missing or invalid: %s", message)
}

// readRefusal explains a refused read: a 401 with unauthorized, else nil, for the caller to
// explain the other statuses.
func readRefusal(resp *http.Response, method auth.Method) error {
	if resp.StatusCode == http.StatusUnauthorized {
		return unauthorized(resp, method)
	}
	return nil
}

// sendsCredentialsInClear tells whether credentials go over plain http to another machine:
// http to localhost or a loopback address stays on this machine.
func sendsCredentialsInClear(serverURL string) bool {
	u, err := url.Parse(serverURL)
	if err != nil || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}
