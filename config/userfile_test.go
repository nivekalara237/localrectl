package config

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const installerConfig = `# localrectl config file
server:
  url: "https://registry.example.com"
  # upload-token: "your-token"
retries: 5
`

func basicSettings(password string) []Setting {
	return []Setting{{Key: "username", Value: "publisher"}, {Key: "password", Value: password}}
}

func readText(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func checkPrivate(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestSetServerSectionCreatesTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lr", "config")
	if err := SetServerSection(path, "basic", basicSettings("1234")); err != nil {
		t.Fatal(err)
	}
	want := "server:\n  basic:\n    username: \"publisher\"\n    password: \"1234\"\n"
	if got := readText(t, path); got != want {
		t.Errorf("file =\n%s\nwant\n%s", got, want)
	}
	checkPrivate(t, path)
	if info, err := os.Stat(filepath.Dir(path)); err == nil && runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Errorf("directory mode = %v, want 0700", info.Mode().Perm())
	}
}

func TestSetServerSectionKeepsTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(installerConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetServerSection(path, "basic", basicSettings(`pa:ss "word"`)); err != nil {
		t.Fatal(err)
	}
	if err := SetServerSection(path, "basic", basicSettings("second")); err != nil {
		t.Fatal(err)
	}
	got := readText(t, path)
	for _, want := range []string{"# localrectl config file", `url: "https://registry.example.com"`, `# upload-token: "your-token"`, "retries: 5", `password: "second"`} {
		if !strings.Contains(got, want) {
			t.Errorf("file does not hold %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "basic:") != 1 || strings.Contains(got, "pa:ss") {
		t.Errorf("the section is not replaced:\n%s", got)
	}
	checkPrivate(t, path)
}

func TestSetServerSectionQuotesTheValues(t *testing.T) {
	isolate(t)
	path := filepath.Join(t.TempDir(), "config")
	const password = `0123: "quoted" # not a comment`
	if err := SetServerSection(path, "basic", []Setting{{Key: "username", Value: "0123"}, {Key: "password", Value: base64.StdEncoding.EncodeToString([]byte(password))}}); err != nil {
		t.Fatal(err)
	}
	c, _ := mustLoad(t, "--config", path)
	if c.Server.Basic.Username != "0123" || c.Server.Basic.Password != password {
		t.Errorf("read back %q, %q", c.Server.Basic.Username, c.Server.Basic.Password)
	}
}

func TestSetServerSectionRefusesANonMapping(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte("- a\n- b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetServerSection(path, "basic", basicSettings("x")); err == nil || !strings.Contains(err.Error(), "not a YAML mapping") {
		t.Errorf("err = %v", err)
	}
	if got := readText(t, path); got != "- a\n- b\n" {
		t.Errorf("the file changed: %q", got)
	}
}

func TestDeleteServerSections(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config")

	if removed, err := DeleteServerSections(path, "basic"); err != nil || removed {
		t.Errorf("missing file: removed %v, err %v", removed, err)
	}

	if err := os.WriteFile(path, []byte(installerConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := DeleteServerSections(path, "basic"); err != nil || removed {
		t.Errorf("no section: removed %v, err %v", removed, err)
	}
	if err := SetServerSection(path, "basic", basicSettings("x")); err != nil {
		t.Fatal(err)
	}
	if removed, err := DeleteServerSections(path, "basic"); err != nil || !removed {
		t.Errorf("removed %v, err %v", removed, err)
	}
	got := readText(t, path)
	if strings.Contains(got, "basic") || !strings.Contains(got, `url: "https://registry.example.com"`) || !strings.Contains(got, "retries: 5") {
		t.Errorf("file =\n%s", got)
	}

	only := filepath.Join(dir, "only")
	if err := SetServerSection(only, "basic", basicSettings("x")); err != nil {
		t.Fatal(err)
	}
	if removed, err := DeleteServerSections(only, "basic"); err != nil || !removed {
		t.Errorf("removed %v, err %v", removed, err)
	}
	if got := strings.TrimSpace(readText(t, only)); got != "{}" {
		t.Errorf("file = %q, want an empty mapping", got)
	}
}

func TestUserFileErrors(t *testing.T) {
	dir := t.TempDir()

	if _, err := DeleteServerSections(dir, "basic"); err == nil {
		t.Error("DeleteServerSections on a directory succeeded")
	}

	broken := filepath.Join(dir, "broken")
	if err := os.WriteFile(broken, []byte("server: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetServerSection(broken, "basic", basicSettings("x")); err == nil || !strings.Contains(err.Error(), broken) {
		t.Errorf("SetServerSection on broken YAML = %v, want an error naming the file", err)
	}

	scalar := filepath.Join(dir, "scalar")
	if err := os.WriteFile(scalar, []byte("server: https://registry.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := DeleteServerSections(scalar, "basic"); err != nil || removed {
		t.Errorf("server is not a mapping: removed %v, err %v", removed, err)
	}
}

func TestSetServerSectionInAReadOnlyDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the mode of a directory does not stop this user")
	}
	readOnly := t.TempDir()
	existing := filepath.Join(readOnly, "config")
	if err := os.WriteFile(existing, []byte(installerConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(readOnly, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o700) })

	if err := SetServerSection(existing, "basic", basicSettings("x")); err == nil {
		t.Error("SetServerSection succeeded in a read-only directory")
	}
	if got := readText(t, existing); got != installerConfig {
		t.Errorf("the file changed:\n%s", got)
	}
	if err := SetServerSection(filepath.Join(readOnly, ".lr", "config"), "basic", basicSettings("x")); err == nil {
		t.Error("SetServerSection created a directory in a read-only one")
	}
}
