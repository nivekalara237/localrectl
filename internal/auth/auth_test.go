package auth

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

func TestBasicAuthorization(t *testing.T) {
	for _, tc := range []struct {
		username, password string
	}{
		{"publisher", "s3cret"},
		{"publisher", "pa:ss:word"},
		{"éloïse", "mot de passe ü"},
	} {
		value, err := Basic{Username: tc.username, Password: tc.password}.Authorization(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		encoded, found := strings.CutPrefix(value, "Basic ")
		if !found {
			t.Fatalf("Authorization = %q, want the Basic scheme", value)
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatalf("%q is not standard base64: %v", encoded, err)
		}
		username, password, _ := strings.Cut(string(decoded), ":")
		if username != tc.username || password != tc.password {
			t.Errorf("decoded %q:%q, want %q:%q", username, password, tc.username, tc.password)
		}
	}
}

func TestTokenAuthorization(t *testing.T) {
	value, err := Token{Value: "abc"}.Authorization(context.Background())
	if err != nil || value != "Bearer abc" {
		t.Errorf("Authorization = %q, %v, want Bearer abc", value, err)
	}
}

func TestSelect(t *testing.T) {
	for _, tc := range []struct {
		name        string
		credentials Credentials
		want        string
	}{
		{"nothing", Credentials{}, ""},
		{"token", Credentials{UploadToken: "t"}, "token"},
		{"basic", Credentials{BasicUsername: "u", BasicPassword: "p"}, "basic"},
		{"basic wins over the token", Credentials{UploadToken: "t", BasicUsername: "u", BasicPassword: "p"}, "basic"},
		{"username alone", Credentials{UploadToken: "t", BasicUsername: "u"}, "token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := Select(tc.credentials)
			got := ""
			if method != nil {
				got = method.Name()
			}
			if got != tc.want {
				t.Errorf("Select() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckBasic(t *testing.T) {
	for _, tc := range []struct {
		username, password, want string
	}{
		{"", "", ""},
		{"u", "p", ""},
		{"u", "p:q", ""},
		{"", "p", "without server.basic.username"},
		{"u", "", "without server.basic.password"},
		{"u:v", "p", "cannot hold ':'"},
	} {
		err := CheckBasic(tc.username, tc.password)
		if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("CheckBasic(%q, %q) = %v, want %q", tc.username, tc.password, err, tc.want)
		}
	}
}
