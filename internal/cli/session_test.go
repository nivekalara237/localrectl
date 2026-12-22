package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nivekalara237/localrectl/internal/httpclient"
	"github.com/nivekalara237/localrectl/internal/util"
)

// sessionServer is a fake server for a publish by upload sessions, as local-registry serves
// it: GET /capabilities, the sessions, PUT …/files for the small files and POST …/publish.
// noCapabilities answers 404 to GET /capabilities, as an older server; partFailures answers
// the next requests of a part with these statuses; lose forgets every session at the first
// part request; statuses answers every request of a kind (see requestKind) with its status;
// badSession opens sessions of no part.
type sessionServer struct {
	*httptest.Server
	mu           sync.Mutex
	capabilities map[string]any
	partSize     int64
	sessions     map[string]*fakeSession
	staged       map[string][]byte
	requests     []string
	partFailures map[int][]int
	lose         bool
	statuses     map[string]int
	badSession   bool
	inFlight     int
	maxInFlight  int
}

type fakeSession struct {
	name  string
	size  int64
	data  []byte
	parts map[int]bool
}

func newSessionServer(t *testing.T) *sessionServer {
	t.Helper()
	s := &sessionServer{partSize: 1024, sessions: map[string]*fakeSession{}, staged: map[string][]byte{}, partFailures: map[int][]int{}}
	s.capabilities = map[string]any{"uploads": map[string]any{
		"sessions": true, "part_size": 1024, "max_parts": 10000, "max_file_size": 1 << 30, "max_simple_file_size": 200 << 20,
	}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *sessionServer) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/billing/artifacts/1.2.0/")
	if r.Method != http.MethodGet || path == r.URL.Path {
		s.requests = append(s.requests, r.Method+" "+path)
	}
	if status := s.statuses[requestKind(r.Method, path)]; status != 0 {
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":"refused with %d"}`, status)
		return
	}

	switch {
	case r.URL.Path == productSchemaPath:
		_, _ = io.WriteString(w, productSchema)
	case r.URL.Path == "/capabilities":
		if s.capabilities == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(s.capabilities)
	case strings.HasPrefix(r.URL.Path, "/billing/releases/"):
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodPut && strings.HasPrefix(path, "files/"):
		s.staged[strings.TrimPrefix(path, "files/")] = body
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{}`)
	case r.Method == http.MethodPost && path == "publish":
		_, _ = io.WriteString(w, `{"product":"billing","version":"1.2.0","files":[]}`)
	case r.Method == http.MethodPost && path == "uploads":
		var request struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		}
		_ = json.Unmarshal(body, &request)
		id := fmt.Sprintf("session%d", len(s.sessions)+1)
		s.sessions[id] = &fakeSession{name: request.Name, size: request.Size, data: make([]byte, request.Size), parts: map[int]bool{}}
		w.WriteHeader(http.StatusCreated)
		described := s.describe(id)
		if s.badSession {
			described["parts_count"] = 0
		}
		_ = json.NewEncoder(w).Encode(described)
	default:
		s.serveSession(w, r, path, body)
	}
}

// requestKind names a request of path, under the version, for statuses: "POST uploads",
// "GET session", "DELETE session", "POST complete"; else the method and the path.
func requestKind(method, path string) string {
	fields := strings.Split(path, "/")
	switch {
	case len(fields) == 2 && fields[0] == "uploads":
		return method + " session"
	case len(fields) == 3 && fields[0] == "uploads" && fields[2] == "complete":
		return method + " complete"
	}
	return method + " " + path
}

// setStatuses replaces statuses between two commands.
func (s *sessionServer) setStatuses(statuses map[string]int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses = statuses
}

// describe returns the session id as the server answers it.
func (s *sessionServer) describe(id string) map[string]any {
	session := s.sessions[id]
	parts := []map[string]any{}
	for number := range session.parts {
		parts = append(parts, map[string]any{"number": number})
	}
	return map[string]any{"upload_id": id, "name": session.name, "size": session.size, "part_size": s.partSize,
		"parts_count": (session.size + s.partSize - 1) / s.partSize, "parts": parts}
}

func (s *sessionServer) serveSession(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	fields := strings.Split(strings.TrimPrefix(path, "uploads/"), "/")
	if s.lose && len(fields) > 1 {
		s.sessions, s.lose = map[string]*fakeSession{}, false
	}
	session, found := s.sessions[fields[0]]
	if !found {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"upload session not found"}`)
		return
	}
	switch {
	case r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(s.describe(fields[0]))
	case r.Method == http.MethodDelete:
		delete(s.sessions, fields[0])
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && fields[1] == "complete":
		var request struct {
			Sha256 string `json:"sha256"`
		}
		_ = json.Unmarshal(body, &request)
		if len(session.parts) != int((session.size+s.partSize-1)/s.partSize) || util.Sha256String(string(session.data)) != request.Sha256 {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"error":"missing parts or sha256 mismatch"}`)
			return
		}
		s.staged[session.name] = session.data
		delete(s.sessions, fields[0])
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{}`)
	case r.Method == http.MethodPut && fields[1] == "parts":
		s.receivePart(w, r, session, fields[2], body)
	}
}

func (s *sessionServer) receivePart(w http.ResponseWriter, r *http.Request, session *fakeSession, rawNumber string, body []byte) {
	number, _ := strconv.Atoi(rawNumber)
	if failures := s.partFailures[number]; len(failures) > 0 {
		s.partFailures[number] = failures[1:]
		status, message := failures[0], "disk failure"
		switch status {
		case http.StatusConflict:
			message = fmt.Sprintf("part %d is being uploaded", number)
		case http.StatusGone: // a version published meanwhile
			status, message = http.StatusConflict, "version billing/1.2.0 is already published and cannot be changed"
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":%q}`, message)
		return
	}
	offset := int64(number-1) * s.partSize
	if want := min(s.partSize, session.size-offset); int64(len(body)) != want || r.Header.Get("X-Checksum-Sha256") != util.Sha256String(string(body)) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"bad part"}`)
		return
	}
	s.inFlight++
	s.maxInFlight = max(s.maxInFlight, s.inFlight)
	s.mu.Unlock()
	time.Sleep(5 * time.Millisecond) // the parts overlap
	s.mu.Lock()
	s.inFlight--
	copy(session.data[offset:], body)
	session.parts[number] = true
	_ = json.NewEncoder(w).Encode(map[string]any{"number": number, "size": len(body)})
}

// partRequests returns how many times each part was sent.
func (s *sessionServer) partRequests() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := map[string]int{}
	for _, request := range s.requests {
		if strings.Contains(request, "/parts/") {
			counts[request[strings.LastIndex(request, "/")+1:]]++
		}
	}
	return counts
}

func (s *sessionServer) sent(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(s.requests), func(r string) bool { return !strings.HasPrefix(r, prefix) })
}

// opened returns how many sessions were opened.
func (s *sessionServer) opened() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Count(strings.Join(s.requests, "\n")+"\n", "POST uploads\n")
}

// smallSessions sends by session every file of at least 1 KiB, without waiting between the new
// attempts.
func smallSessions(t *testing.T) {
	t.Helper()
	unit, wait := thresholdUnit, sessionRetryWait
	thresholdUnit, sessionRetryWait = 1024, 0
	t.Cleanup(func() { thresholdUnit, sessionRetryWait = unit, wait })
	t.Setenv("LOCAL_REGISTRY_TRANSFER_UPLOAD_SESSION_THRESHOLD_MB", "1")
}

// sessionDir returns a directory with big.bin, of size random bytes, and small.txt, with a
// product card beside it.
func sessionDir(t *testing.T, size int) (root, productCard string, content []byte) {
	t.Helper()
	dir := t.TempDir()
	root = filepath.Join(dir, "out")
	content = make([]byte, size)
	_, _ = rand.Read(content)
	write(t, filepath.Join(root, "big.bin"), string(content))
	write(t, filepath.Join(root, "small.txt"), "small")
	return root, write(t, filepath.Join(dir, "registry.yaml"), "name: billing\n"), content
}

func publishSession(t *testing.T, s *sessionServer, root, productCard string, args ...string) result {
	t.Helper()
	return publish(t, s.URL, append([]string{"--root", root, "--product-file", productCard, "--version", "1.2.0", "--no-color"}, args...)...)
}

func uploadStates(t *testing.T, home string) []string {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Join(home, ".lr", "uploads"))
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestPublishSession(t *testing.T) {
	isolate(t)
	smallSessions(t)
	s := newSessionServer(t)
	root, productCard, content := sessionDir(t, 5*1024+100)

	r := publishSession(t, s, root, productCard, "--connections", "3")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	if !bytes.Equal(s.staged["big.bin"], content) {
		t.Fatalf("big.bin staged with %d bytes, differs from the file", len(s.staged["big.bin"]))
	}
	if string(s.staged["small.txt"]) != "small" || s.staged["registry.yaml"] == nil {
		t.Errorf("small files not sent with PUT: %v", s.sent("PUT files/"))
	}
	if slices.Contains(s.sent("PUT files/"), "PUT files/big.bin") {
		t.Error("big.bin sent with PUT too")
	}
	if got := len(s.partRequests()); got != 6 {
		t.Errorf("%d parts sent, want 6", got)
	}
	if s.maxInFlight < 2 || s.maxInFlight > 3 {
		t.Errorf("%d parts at the same time, want 2 or 3", s.maxInFlight)
	}
	if !strings.HasPrefix(r.stdout, "billing 1.2.0: PUBLISHED, 3 files (5.1 KiB)") {
		t.Errorf("stdout = %q", r.stdout)
	}
	if !finalLine("big.bin", "5.1 KiB", "✓").MatchString(r.stderr) {
		t.Errorf("stderr = %s", r.stderr)
	}
}

func TestPublishSessionRetriesAPart(t *testing.T) {
	isolate(t)
	smallSessions(t)
	s := newSessionServer(t)
	s.partFailures[2] = []int{http.StatusInternalServerError, http.StatusConflict, http.StatusUnprocessableEntity}
	root, productCard, content := sessionDir(t, 3*1024)

	r := publishSession(t, s, root, productCard, "--retries", "3", "--connections", "1")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	if !bytes.Equal(s.staged["big.bin"], content) {
		t.Fatal("big.bin differs")
	}
	if got := s.partRequests(); got["2"] != 4 || got["1"] != 1 || got["3"] != 1 {
		t.Errorf("parts sent %v: only part 2 is sent again, 3 times", got)
	}
}

func TestPublishSessionResume(t *testing.T) {
	home := isolate(t)
	smallSessions(t)
	s := newSessionServer(t)
	s.partFailures[3] = []int{http.StatusServiceUnavailable}
	root, productCard, content := sessionDir(t, 4*1024)

	r := publishSession(t, s, root, productCard, "--connections", "1")
	if r.err == nil || !strings.Contains(r.err.Error(), "upload big.bin: part 3:") {
		t.Fatalf("err = %v", r.err)
	}
	if len(uploadStates(t, home)) != 1 {
		t.Fatalf("no upload state kept: %v", uploadStates(t, home))
	}
	if len(s.sent("DELETE")) != 0 {
		t.Error("a session that can be resumed was abandoned")
	}

	s.mu.Lock()
	s.requests = nil
	s.mu.Unlock()
	r = publishSession(t, s, root, productCard, "--connections", "1")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	if !bytes.Equal(s.staged["big.bin"], content) {
		t.Fatal("big.bin differs")
	}
	if got := s.partRequests(); len(got) != 2 || got["3"] != 1 || got["4"] != 1 {
		t.Errorf("parts sent on resume %v, want only 3 and 4", got)
	}
	if s.opened() != 0 {
		t.Error("a new session was opened instead of resuming")
	}
	if len(uploadStates(t, home)) != 0 {
		t.Errorf("upload state left: %v", uploadStates(t, home))
	}
}

func TestPublishSessionLost(t *testing.T) {
	isolate(t)
	smallSessions(t)
	s := newSessionServer(t)
	s.lose = true
	root, productCard, content := sessionDir(t, 2*1024)

	r := publishSession(t, s, root, productCard, "-v")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	if !bytes.Equal(s.staged["big.bin"], content) {
		t.Fatal("big.bin differs")
	}
	if s.opened() != 2 || !strings.Contains(r.stderr, "a new one is opened") {
		t.Errorf("%d sessions opened\nstderr: %s", s.opened(), r.stderr)
	}
}

func TestPublishSessionAlreadyPublished(t *testing.T) {
	home := isolate(t)
	smallSessions(t)
	s := newSessionServer(t)
	s.partFailures[1] = []int{http.StatusGone} // answered 409 already published
	root, productCard, _ := sessionDir(t, 2*1024)

	r := publishSession(t, s, root, productCard, "--if-exists", "skip", "--connections", "1")
	if r.err != nil || !strings.Contains(r.stdout, "SKIPPED") {
		t.Fatalf("stdout = %q, err = %v", r.stdout, r.err)
	}
	if len(s.sent("DELETE")) != 1 || len(uploadStates(t, home)) != 0 {
		t.Errorf("the session is not abandoned: %v, states %v", s.sent("DELETE"), uploadStates(t, home))
	}
}

func TestPublishSessionFinalRefusal(t *testing.T) {
	home := isolate(t)
	smallSessions(t)
	s := newSessionServer(t)
	s.partFailures[1] = []int{http.StatusUnprocessableEntity, http.StatusUnprocessableEntity}
	root, productCard, _ := sessionDir(t, 2*1024)

	r := publishSession(t, s, root, productCard, "--retries", "1", "--connections", "1")
	if r.err == nil || !strings.Contains(r.err.Error(), "upload big.bin: part 1: disk failure") {
		t.Fatalf("err = %v", r.err)
	}
	if len(s.sent("DELETE")) != 1 || len(uploadStates(t, home)) != 0 {
		t.Errorf("a refused session is kept: %v, states %v", s.sent("DELETE"), uploadStates(t, home))
	}
	if slices.Contains(s.sent("POST"), "POST publish") {
		t.Error("published after a failure")
	}
}

func TestPublishSessionNotUsed(t *testing.T) {
	for label, setup := range map[string]func(s *sessionServer){
		"older server":      func(s *sessionServer) { s.capabilities = nil },
		"sessions disabled": func(s *sessionServer) { s.capabilities["uploads"].(map[string]any)["sessions"] = false },
	} {
		t.Run(label, func(t *testing.T) {
			isolate(t)
			smallSessions(t)
			s := newSessionServer(t)
			setup(s)
			root, productCard, content := sessionDir(t, 2*1024)

			r := publishSession(t, s, root, productCard)
			if r.err != nil {
				t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
			}
			if !bytes.Equal(s.staged["big.bin"], content) || s.opened() != 0 {
				t.Errorf("big.bin not sent with PUT: %v", s.requests)
			}
		})
	}
}

func TestPublishSessionTooLarge(t *testing.T) {
	isolate(t)
	smallSessions(t)
	s := newSessionServer(t)
	s.capabilities["uploads"].(map[string]any)["max_file_size"] = 1500
	root, productCard, _ := sessionDir(t, 2*1024)

	r := publishSession(t, s, root, productCard)
	if r.err == nil || !strings.Contains(r.err.Error(), "big.bin is 2.0 KiB: the server accepts files up to 1.5 KiB") {
		t.Fatalf("err = %v", r.err)
	}
	if s.opened() != 0 {
		t.Error("a session was opened")
	}
}

func TestPublishSessionDryRun(t *testing.T) {
	isolate(t)
	smallSessions(t)
	s := newSessionServer(t)
	root, productCard, _ := sessionDir(t, 5*1024+1)

	r := publishSession(t, s, root, productCard, "--dry-run")
	if r.err != nil || !strings.Contains(r.stderr, "upload session of 6 parts (not sent: dry run)") {
		t.Fatalf("err = %v\nstderr: %s", r.err, r.stderr)
	}
	if len(s.sent("POST")) != 0 || len(s.sent("PUT")) != 0 {
		t.Errorf("a dry run sent %v", s.requests)
	}
}

func TestPublishSessionParallel(t *testing.T) {
	isolate(t)
	smallSessions(t)
	s := newSessionServer(t)
	root, productCard, content := sessionDir(t, 3*1024)
	write(t, filepath.Join(root, "other.bin"), string(content))

	r := publishSession(t, s, root, productCard, "--parallel", "2", "--connections", "2")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	if !bytes.Equal(s.staged["big.bin"], content) || !bytes.Equal(s.staged["other.bin"], content) {
		t.Fatal("a file sent by session differs")
	}
}

func TestPublishConnectionsFlag(t *testing.T) {
	isolate(t)
	root, productCard := publishDir(t)
	for _, value := range []string{"0", "17"} {
		r := publish(t, "http://localhost:1", "--root", root, "--product-file", productCard, "--version", "1.2.0", "--connections", value)
		if r.err == nil || !strings.Contains(r.err.Error(), "--connections must be between 1 and 16, not "+value) {
			t.Errorf("--connections %s: err = %v", value, r.err)
		}
	}
}

func TestSessionRefusal(t *testing.T) {
	answer := func(status int, message string) *http.Response {
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"error":%q}`, message)))}
	}
	if err := sessionRefusal(answer(http.StatusNotFound, "upload session not found"), nil); !strings.Contains(err.Error(), errSessionLost.Error()) {
		t.Errorf("404: %v", err)
	}
	busy := sessionRefusal(answer(http.StatusConflict, "part 3 is being uploaded"), nil)
	if !retryableSessionError(busy) || strings.Contains(busy.Error(), "already published") {
		t.Errorf("busy 409: %v", busy)
	}
	published := sessionRefusal(answer(http.StatusConflict, "version billing/1.2.0 is already published and cannot be changed"), nil)
	if retryableSessionError(published) || !strings.Contains(published.Error(), errAlreadyPublished.Error()) {
		t.Errorf("published 409: %v", published)
	}
	if !putOnlyFile("registry.yaml") || !putOnlyFile("artifacts.json") || putOnlyFile("model.safetensors") {
		t.Error("putOnlyFile")
	}
}

func TestPublishSessionDebugMessages(t *testing.T) {
	isolate(t)
	smallSessions(t)
	s := newSessionServer(t)
	root, productCard, _ := sessionDir(t, 3*1024)

	r := publishSession(t, s, root, productCard, "--connections", "2", "-v")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	for _, want := range []string{
		"capabilities", `part_size="1.0 KiB"`,
		"upload session not used", "file=small.txt", `reason="smaller than transfer.upload-session-threshold-mb"`,
		"file=registry.yaml",
		"upload session used", "file=big.bin", `threshold="1.0 KiB"`,
		"parts=3", "to_send=3", "connections=2",
		"part sent", "attempts=1", "speed=",
		"upload session completed", "duration=",
	} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr misses %q:\n%s", want, r.stderr)
		}
	}
	if strings.Count(r.stderr, "part sent") != 3 {
		t.Errorf("want one \"part sent\" per part:\n%s", r.stderr)
	}
}

func TestPublishSessionSinglePart(t *testing.T) {
	isolate(t)
	smallSessions(t)
	s := newSessionServer(t)
	root, productCard, content := sessionDir(t, 1024)

	r := publishSession(t, s, root, productCard, "-v")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	if !bytes.Equal(s.staged["big.bin"], content) || s.opened() != 0 {
		t.Errorf("big.bin, a single part, not sent with PUT: %v", s.requests)
	}
	if !strings.Contains(r.stderr, `reason="a single part: a PUT sends it with fewer requests"`) {
		t.Errorf("stderr misses the reason:\n%s", r.stderr)
	}
}

func TestPublishSessionDisabled(t *testing.T) {
	isolate(t)
	smallSessions(t)
	t.Setenv("LOCAL_REGISTRY_TRANSFER_UPLOAD_SESSION_THRESHOLD_MB", "0")
	s := newSessionServer(t)
	root, productCard, content := sessionDir(t, 5*1024)

	r := publishSession(t, s, root, productCard, "-v")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	if !bytes.Equal(s.staged["big.bin"], content) || s.opened() != 0 {
		t.Errorf("big.bin not sent with PUT: %v", s.requests)
	}
	if !strings.Contains(r.stderr, `reason="disabled: transfer.upload-session-threshold-mb is 0"`) {
		t.Errorf("stderr misses the reason:\n%s", r.stderr)
	}
}

func TestPublishSessionServerRefusals(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statuses   map[string]int
		badSession bool
		want       string
		kept       bool // the state of the session stays, to resume it
	}{
		{"open refused", map[string]int{"POST uploads": http.StatusUnprocessableEntity}, false, "refused with 422", false},
		{"invalid session", nil, true, "the server opened an invalid upload session: 0 parts of 1024 bytes", false},
		{"complete failed", map[string]int{"POST complete": http.StatusInternalServerError}, false, "HTTP 500", true},
		{"complete refused, abort failed", map[string]int{"POST complete": http.StatusBadRequest, "DELETE session": http.StatusInternalServerError}, false, "refused with 400", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := isolate(t)
			smallSessions(t)
			s := newSessionServer(t)
			s.statuses, s.badSession = tc.statuses, tc.badSession
			root, productCard, _ := sessionDir(t, 2*1024)

			r := publishSession(t, s, root, productCard, "--retries", "0", "-v")
			if r.err == nil || !strings.Contains(r.err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", r.err, tc.want)
			}
			if kept := len(uploadStates(t, home)) == 1; kept != tc.kept {
				t.Errorf("state kept = %t, want %t", kept, tc.kept)
			}
			if slices.Contains(s.sent("POST"), "POST publish") {
				t.Error("published after a failure")
			}
		})
	}
}

func TestPublishSessionCompleteFailedThenResumeRefused(t *testing.T) {
	home := isolate(t)
	smallSessions(t)
	s := newSessionServer(t)
	s.statuses = map[string]int{"POST complete": http.StatusInternalServerError}
	root, productCard, _ := sessionDir(t, 2*1024)

	r := publishSession(t, s, root, productCard, "--retries", "0", "-v")
	if r.err == nil || !strings.Contains(r.stderr, "upload session not completed") {
		t.Fatalf("err = %v\nstderr: %s", r.err, r.stderr)
	}
	if len(uploadStates(t, home)) != 1 {
		t.Fatal("the state of a session that failed to complete must stay")
	}

	s.setStatuses(map[string]int{"GET session": http.StatusInternalServerError})
	r = publishSession(t, s, root, productCard, "--retries", "0")
	if r.err == nil || !strings.Contains(r.err.Error(), "HTTP 500") {
		t.Fatalf("err = %v: a session the server cannot describe is not reopened", r.err)
	}
	if s.opened() != 1 {
		t.Errorf("%d sessions opened, want 1", s.opened())
	}
}

func TestCapabilitiesUnreachable(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	p, _ := newUploadCmd(t, closed.URL, token, 0)
	if p.capabilities(context.Background()).Uploads.Sessions {
		t.Error("sessions used without capabilities")
	}
}

func TestUsesSessionPutOnlyFiles(t *testing.T) {
	p, _ := newUploadCmd(t, "http://127.0.0.1:1", token, 0)
	p.cfg.Transfer.UploadSessionThresholdMB = 1
	for _, name := range []string{productCardName, changelogName, "artifacts.json", "metadata.json"} {
		if session, err := p.usesSession(context.Background(), name, 10<<20); session || err != nil {
			t.Errorf("%s: session = %t, err = %v, want a PUT", name, session, err)
		}
	}
}

func TestSendPartsFileShorterThanSession(t *testing.T) {
	p, _ := newUploadCmd(t, "http://127.0.0.1:1", token, 0)
	session := &uploadSession{UploadID: "s", Name: "a.tar.gz", Size: 2048, PartSize: 1024, PartsCount: 2}
	progress := &sharedProgress{progress: p.progress("a.tar.gz"), total: session.Size}

	_, _, err := p.sendParts(context.Background(), session, map[int]bool{}, writeAsset(t, "short"), progress)
	if err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
		t.Errorf("err = %v, want the file read short", err)
	}
	if _, _, err = p.sendParts(context.Background(), session, nil, filepath.Join(t.TempDir(), "none"), progress); err == nil {
		t.Error("no error for a missing file")
	}
}

func TestWithConnectionInterrupted(t *testing.T) {
	p, _ := newUploadCmd(t, "http://127.0.0.1:1", token, 0)
	for range cap(p.connectionSlots) {
		p.connectionSlots <- struct{}{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.withConnection(ctx, func() error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the interruption while every connection is busy", err)
	}
}

func TestRetryableSessionError(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{errors.New("connection reset"), true},
		{context.Canceled, false},
		{errSessionLost, false},
		{errAlreadyPublished, false},
		{&sessionError{http.StatusServiceUnavailable, errors.New("busy")}, true},
		{&sessionError{http.StatusTooManyRequests, errors.New("too many")}, true},
		{&sessionError{http.StatusUnprocessableEntity, errors.New("bad sha256")}, true},
		{&sessionError{http.StatusConflict, errSessionBusy}, true},
		{&sessionError{http.StatusBadRequest, errors.New("bad length")}, false},
	} {
		if got := retryableSessionError(tc.err); got != tc.want {
			t.Errorf("retryableSessionError(%v) = %t, want %t", tc.err, got, tc.want)
		}
	}
}

func TestSessionCallWithoutToken(t *testing.T) {
	p, _ := newUploadCmd(t, "http://127.0.0.1:1", "", 0)
	err := p.sessionCall(context.Background(), http.MethodGet, "x", &httpclient.RequestOptions{}, nil)
	if err == nil || !strings.Contains(err.Error(), "LOCAL_REGISTRY_UPLOAD_TOKEN") {
		t.Errorf("err = %v", err)
	}
}
