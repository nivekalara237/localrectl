package cli

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// parallelServer is a fake server for a publish with --parallel: each PUT waits a little, so
// the uploads overlap, and the server records how many run at the same time. The file named
// refused is answered status.
type parallelServer struct {
	*httptest.Server
	mu          sync.Mutex
	requests    []string
	inFlight    int
	maxInFlight int
}

func newParallelServer(t *testing.T, refused string, status int) *parallelServer {
	t.Helper()
	s := &parallelServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case r.URL.Path == productSchemaPath:
			_, _ = io.WriteString(w, productSchema)
			return
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
			return
		}

		s.mu.Lock()
		s.requests = append(s.requests, r.Method+" "+r.URL.Path)
		s.inFlight++
		s.maxInFlight = max(s.maxInFlight, s.inFlight)
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.inFlight--
			s.mu.Unlock()
		}()

		switch {
		case r.Method == http.MethodPut && refused != "" && strings.HasSuffix(r.URL.Path, "/files/"+refused):
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"error":"%s refused"}`, refused)
		case r.Method == http.MethodPut:
			time.Sleep(50 * time.Millisecond)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{}`)
		default:
			_, _ = io.WriteString(w, `{"product":"billing","version":"1.2.0","files":["a.txt"]}`)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *parallelServer) sent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// parallelDir returns a directory of count files, f1.txt to f<count>.txt, and a product card.
func parallelDir(t *testing.T, count int) (root, productCard string) {
	t.Helper()
	dir := t.TempDir()
	root = filepath.Join(dir, "out")
	for number := 1; number <= count; number++ {
		write(t, filepath.Join(root, fmt.Sprintf("f%d.txt", number)), "data")
	}
	return root, write(t, filepath.Join(dir, "registry.yaml"), "name: billing\n")
}

func TestPublishParallel(t *testing.T) {
	isolate(t)
	srv := newParallelServer(t, "", 0)
	root, productCard := parallelDir(t, 6)

	r := publish(t, srv.URL, "--root", root, "--product-file", productCard, "--version", "1.2.0", "--parallel", "3", "--no-color")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	if !regexp.MustCompile(`^billing 1\.2\.0: PUBLISHED, 7 files \(38 B\) in \d+ms\n$`).MatchString(r.stdout) {
		t.Errorf("stdout = %q", r.stdout)
	}
	sent := srv.sent()
	if len(sent) != 8 || sent[7] != "POST /billing/artifacts/1.2.0/publish" {
		t.Errorf("sent %v: want the 7 files, then the publish", sent)
	}
	if srv.maxInFlight != 3 {
		t.Errorf("%d uploads at the same time, want 3", srv.maxInFlight)
	}
	for number := 1; number <= 6; number++ {
		if want := finalLine(fmt.Sprintf("f%d.txt", number), "4 B", "✓"); !want.MatchString(r.stderr) {
			t.Errorf("no line %s in stderr: %s", want, r.stderr)
		}
	}
}

func TestPublishParallelDefaultIsOneAtATime(t *testing.T) {
	isolate(t)
	srv := newParallelServer(t, "", 0)
	root, productCard := parallelDir(t, 3)

	r := publish(t, srv.URL, "--root", root, "--product-file", productCard, "--version", "1.2.0")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	want := []string{
		"PUT /billing/artifacts/1.2.0/files/f1.txt", "PUT /billing/artifacts/1.2.0/files/f2.txt",
		"PUT /billing/artifacts/1.2.0/files/f3.txt", "PUT /billing/artifacts/1.2.0/files/registry.yaml",
		"POST /billing/artifacts/1.2.0/publish",
	}
	if !slices.Equal(srv.sent(), want) || srv.maxInFlight != 1 {
		t.Errorf("sent %v, %d at the same time", srv.sent(), srv.maxInFlight)
	}
}

func TestPublishParallelFailureStopsTheOthers(t *testing.T) {
	isolate(t)
	srv := newParallelServer(t, "f1.txt", http.StatusBadRequest)
	root, productCard := parallelDir(t, 8)

	r := publish(t, srv.URL, "--root", root, "--product-file", productCard, "--version", "1.2.0", "--parallel", "2")
	if r.err == nil || !strings.Contains(r.err.Error(), "upload f1.txt: f1.txt refused") {
		t.Fatalf("err = %v, want the refusal of f1.txt", r.err)
	}
	sent := srv.sent()
	if slices.Contains(sent, "POST /billing/artifacts/1.2.0/publish") {
		t.Errorf("published after a failure: %v", sent)
	}
	if len(sent) > 3 {
		t.Errorf("sent %v: the files not started must not be sent after a failure", sent)
	}
}

func TestPublishParallelIfExistsSkip(t *testing.T) {
	isolate(t)
	srv := newParallelServer(t, "f2.txt", http.StatusConflict)
	root, productCard := parallelDir(t, 4)

	r := publish(t, srv.URL, "--root", root, "--product-file", productCard, "--version", "1.2.0", "--parallel", "4",
		"--if-exists", "skip", "-o", "json")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	if !strings.Contains(r.stdout, `"status": "SKIPPED"`) {
		t.Errorf("stdout = %s", r.stdout)
	}
	if slices.Contains(srv.sent(), "POST /billing/artifacts/1.2.0/publish") {
		t.Errorf("published after a conflict: %v", srv.sent())
	}
}

func TestPublishParallelDryRun(t *testing.T) {
	isolate(t)
	srv := newParallelServer(t, "", 0)
	root, productCard := parallelDir(t, 3)

	r := publish(t, srv.URL, "--root", root, "--product-file", productCard, "--version", "1.2.0", "--parallel", "3", "--dry-run")
	if r.err != nil || r.stdout != "billing 1.2.0: DRY-RUN, 4 files (26 B)\n" {
		t.Errorf("stdout = %q, err = %v", r.stdout, r.err)
	}
	if len(srv.sent()) != 0 {
		t.Errorf("dry run sent %v", srv.sent())
	}
	if first, last := strings.Index(r.stderr, "[1/4] f1.txt"), strings.Index(r.stderr, "[4/4] registry.yaml"); first < 0 || last < first {
		t.Errorf("dry run lines out of order: %s", r.stderr)
	}
}

func TestUploadBoard(t *testing.T) {
	var out bytes.Buffer
	board := newUploadBoard(&out, false, 2, 30)
	board.overall.live = true
	first, second := board.track("[1/2] a.zip"), board.track("[2/2] b.zip")

	first.Update(0, 10)
	first.Update(10, 10)
	second.Update(20, 20)
	if board.sent != 30 {
		t.Errorf("sent = %d, want 30", board.sent)
	}
	second.Update(0, 20) // a retry takes back the bytes sent before
	if board.sent != 10 {
		t.Errorf("sent after a retry = %d, want 10", board.sent)
	}
	first.Done()
	first.Fail() // an ended file is not drawn again
	second.Update(20, 20)
	second.Skip()
	board.close()

	got := out.String()
	for _, want := range []*regexp.Regexp{finalLine("[1/2] a.zip", "10 B", "✓\n"), finalLine("[2/2] b.zip", "20 B", "–\n")} {
		if !want.MatchString(got) {
			t.Errorf("no %s in %q", want, got)
		}
	}
	for _, want := range []string{"[1/2 files]", "[2/2 files]", "100%"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
	if strings.Count(got, "a.zip") != 1 || !strings.HasSuffix(got, "\r"+clearLine) {
		t.Errorf("output = %q", got)
	}
}

func TestUploadBoardNotLive(t *testing.T) {
	var out bytes.Buffer
	board := newUploadBoard(&out, false, 1, 10)
	line := board.track("[1/1] a.zip")
	line.Update(10, 10)
	line.Done()
	board.close()
	if got := out.String(); !regexp.MustCompile("^" + finalLine("[1/1] a.zip", "10 B", "✓\n").String() + "$").MatchString(got) {
		t.Errorf("output = %q: only the final lines elsewhere than on a terminal", got)
	}
}
