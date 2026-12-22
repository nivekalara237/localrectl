// Package auth builds the Authorization header that localrectl sends to the server. Each
// authentication method of the server (token, basic, and later jwt, oidc, ldap) is a Method.
package auth

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
)

// Method is one way to authenticate to the server.
type Method interface {
	// Name is the name of the method, as the server and 'localrectl config' call it.
	Name() string
	// Authorization returns the value of the Authorization header. It takes a context for the
	// methods that will have to fetch or refresh a token first.
	Authorization(ctx context.Context) (string, error)
}

// Basic sends a username and a password (RFC 7617), encoded in UTF-8 as the server announces.
type Basic struct {
	Username string
	Password string
}

// Name returns "basic".
func (Basic) Name() string { return "basic" }

// Authorization returns "Basic base64(username:password)".
func (b Basic) Authorization(context.Context) (string, error) {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(b.Username+":"+b.Password)), nil
}

// Token sends the upload token of the server.
type Token struct {
	Value string
}

// Name returns "token".
func (Token) Name() string { return "token" }

// Authorization returns "Bearer <token>".
func (t Token) Authorization(context.Context) (string, error) {
	return "Bearer " + t.Value, nil
}

// Credentials are the credentials found in the configuration, for every method.
type Credentials struct {
	UploadToken   string
	BasicUsername string
	BasicPassword string
}

// CheckBasic tells what is wrong with a username and a password given together, or nil.
func CheckBasic(username, password string) error {
	switch {
	case username == "" && password == "":
		return nil
	case username == "":
		return errors.New("server.basic.password is set without server.basic.username")
	case password == "":
		return errors.New("server.basic.username is set without server.basic.password")
	case strings.Contains(username, ":"):
		return errors.New("server.basic.username cannot hold ':': the Basic header splits on the first one")
	}
	return nil
}

// Select returns the method of the credentials, or nil when there are none: the username and
// password win over the upload token.
func Select(credentials Credentials) Method {
	if credentials.BasicUsername != "" && credentials.BasicPassword != "" {
		return Basic{Username: credentials.BasicUsername, Password: credentials.BasicPassword}
	}
	if credentials.UploadToken != "" {
		return Token{Value: credentials.UploadToken}
	}
	return nil
}
