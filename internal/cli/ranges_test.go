package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

	"github.com/nivekalara237/localrectl/config"
	"github.com/nivekalara237/localrectl/internal/logging"
	"github.com/nivekalara237/localrectl/internal/util"
)

// rangeServer serves the release.json of billing 1.2.0 with one file, big.bin, and the file
// with Range support. cutAfter closes the connection after that many bytes, for the next
// cutRequests requests of the range cutRange; noRanges answers the whole file to a range;
// rangeStatus answers that status to every range; shiftedRanges serves every range from the
// second byte, a Content-Range that does not start where asked.
type rangeServer struct {
	*httptest.Server
	content []byte

	mu            sync.Mutex
	cutRange      string
	cutAfter      int
	cutRequests   int
	noRanges      bool
	rangeStatus   int
	shiftedRanges bool
	served        int64
	ranges        []string
	encodings     []string
	inFlight      int
	maxInFlight   int
}

func newRangeServer(t *testing.T, size int) *rangeServer {
	t.Helper()
	s := &rangeServer{content: make([]byte, size)}
	_, _ = rand.Read(s.content)
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *rangeServer) serve(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.URL.Path, "/releases/") {
		_ = json.NewEncoder(w).Encode(map[string]any{"product": "billing", "version": "1.2.0", "artifacts": []map[string]any{{
			"name": "big.bin", "kind": "file", "size": len(s.content), "sha256": util.Sha256String(string(s.content)),
		}}})
		return
	}
	if r.URL.Path != "/billing/artifacts/1.2.0/files/big.bin" {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	s.mu.Lock()
	s.ranges = append(s.ranges, r.Header.Get("Range"))
	s.encodings = append(s.encodings, r.Header.Get("Accept-Encoding"))
	s.inFlight++
	s.maxInFlight = max(s.maxInFlight, s.inFlight)
	cut := s.cutRequests > 0 && r.Header.Get("Range") == s.cutRange
	if cut {
		s.cutRequests--
	}
	noRanges, rangeStatus, shiftedRanges, cutAfter := s.noRanges, s.rangeStatus, s.shiftedRanges, s.cutAfter
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight--
		s.mu.Unlock()
	}()
	time.Sleep(5 * time.Millisecond) // the ranges overlap

	if rangeStatus != 0 && r.Header.Get("Range") != "" {
		w.WriteHeader(rangeStatus)
		_, _ = io.WriteString(w, `{"error":"disk failure"}`)
		return
	}
	if shiftedRanges && r.Header.Get("Range") != "" {
		r.Header.Set("Range", "bytes=1-1")
	}
	if noRanges {
		r.Header.Del("Range")
	}
	counter := &countingWriter{ResponseWriter: w, server: s}
	if cut {
		counter.limit = cutAfter
	}
	http.ServeContent(counter, r, "big.bin", time.Time{}, bytes.NewReader(s.content))
	if cut {
		connection, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = connection.Close()
		}
	}
}

// countingWriter counts the bytes of the body served, and stops after limit bytes when set.
type countingWriter struct {
	http.ResponseWriter
	server  *rangeServer
	limit   int
	written int
}

func (c *countingWriter) Write(b []byte) (int, error) {
	if c.limit > 0 {
		if c.written >= c.limit {
			return 0, io.ErrClosedPipe
		}
		b = b[:min(len(b), c.limit-c.written)]
	}
	n, err := c.ResponseWriter.Write(b)
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	c.written += n
	c.server.mu.Lock()
	c.server.served += int64(n)
	c.server.mu.Unlock()
	return n, err
}

// smallRanges downloads by ranges every file of at least 1 KiB, in chunks of 1 KiB, without
// waiting between the new attempts.
func smallRanges(t *testing.T) {
	t.Helper()
	unit, chunk, wait := thresholdUnit, rangeChunkSize, rangeRetryWait
	thresholdUnit, rangeChunkSize, rangeRetryWait = 1024, 1024, 0
	t.Cleanup(func() { thresholdUnit, rangeChunkSize, rangeRetryWait = unit, chunk, wait })
	t.Setenv("LOCAL_REGISTRY_TRANSFER_DOWNLOAD_RANGES_THRESHOLD_MB", "1")
}

func downloadBig(t *testing.T, s *rangeServer, dir string, args ...string) result {
	t.Helper()
	return run(t, append([]string{"download", "billing", "--server-url", s.URL, "--no-color", "--file", "big.bin", "-d", dir}, args...)...)
}

func checkBigFile(t *testing.T, s *rangeServer, dir string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, "big.bin"))
	if err != nil || !bytes.Equal(got, s.content) {
		t.Fatalf("big.bin differs from the served file (%d bytes, %v)", len(got), err)
	}
	for _, leftover := range []string{".big.bin.part", ".big.bin.part.json"} {
		if _, err := os.Stat(filepath.Join(dir, leftover)); err == nil {
			t.Errorf("%s left after the download", leftover)
		}
	}
}

func TestDownloadRanges(t *testing.T) {
	isolate(t)
	smallRanges(t)
	s := newRangeServer(t, 10*1024+300)
	dir := t.TempDir()

	r := downloadBig(t, s, dir, "--connections", "3", "--retries", "0")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	checkBigFile(t, s, dir)
	if len(s.ranges) != 11 || s.ranges[0] == "" {
		t.Errorf("ranges = %v, want 11 ranges of 1 KiB", s.ranges)
	}
	if s.maxInFlight != 3 {
		t.Errorf("%d ranges at the same time, want 3", s.maxInFlight)
	}
	for _, encoding := range s.encodings {
		if encoding != "identity" {
			t.Errorf("Accept-Encoding = %q, want identity", encoding)
		}
	}
	if !finalLine("[1/1] big.bin", "10.3 KiB", "✓").MatchString(r.stderr) {
		t.Errorf("stderr = %s", r.stderr)
	}
}

func TestDownloadRangesRetryInTheMiddleOfAChunk(t *testing.T) {
	isolate(t)
	smallRanges(t)
	s := newRangeServer(t, 4*1024)
	s.cutRange, s.cutAfter, s.cutRequests = "bytes=0-1023", 300, 1
	dir := t.TempDir()

	r := downloadBig(t, s, dir, "--connections", "1", "--retries", "3")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	checkBigFile(t, s, dir)
	s.Close() // every answer is counted
	if s.ranges[1] != "bytes=300-1023" {
		t.Errorf("ranges = %v: the cut chunk must be taken up at byte 300", s.ranges)
	}
	if s.served != int64(len(s.content)) {
		t.Errorf("served %d bytes for a file of %d: a byte was sent twice", s.served, len(s.content))
	}
}

func TestDownloadRangesResume(t *testing.T) {
	isolate(t)
	smallRanges(t)
	s := newRangeServer(t, 4*1024)
	s.cutRange, s.cutAfter, s.cutRequests = "bytes=1024-2047", 100, 1
	dir := t.TempDir()

	// The first chunk is written, then the second one is cut and no new attempt is allowed.
	r := downloadBig(t, s, dir, "--connections", "1", "--retries", "0")
	if r.err == nil {
		t.Fatal("a cut download succeeded")
	}
	s.mu.Lock()
	s.cutAfter, s.cutRequests, s.ranges, s.served = 0, 0, nil, 0
	s.mu.Unlock()
	if _, err := os.Stat(filepath.Join(dir, ".big.bin.part.json")); err != nil {
		t.Fatalf("no resume state after a failure: %v", err)
	}

	r = downloadBig(t, s, dir, "--connections", "1", "--retries", "0", "-o", "json")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	checkBigFile(t, s, dir)
	for _, done := range s.ranges {
		if done == "bytes=0-1023" {
			t.Errorf("ranges = %v: the chunk written before the failure was asked again", s.ranges)
		}
	}
	if !strings.Contains(r.stdout, `"resumed_bytes": 1024`) {
		t.Errorf("stdout = %s", r.stdout)
	}
}

func TestDownloadRangesNoResume(t *testing.T) {
	isolate(t)
	smallRanges(t)
	s := newRangeServer(t, 3*1024)
	s.cutRange, s.cutAfter, s.cutRequests = "bytes=1024-2047", 100, 1
	dir := t.TempDir()

	if r := downloadBig(t, s, dir, "--connections", "1", "--retries", "0", "--no-resume"); r.err == nil {
		t.Fatal("a cut download succeeded")
	}
	for _, leftover := range []string{".big.bin.part", ".big.bin.part.json"} {
		if _, err := os.Stat(filepath.Join(dir, leftover)); err == nil {
			t.Errorf("%s kept with --no-resume", leftover)
		}
	}
}

func TestDownloadRangesStaleState(t *testing.T) {
	for _, tc := range []struct {
		name, part, state string
	}{
		{"another file", strings.Repeat("x", 3*1024), `{"sha256":"%[2]s","size":3072,"chunk_size":1024,"done":[0]}`},
		{"part of another size", strings.Repeat("x", 1024), `{"sha256":"%[1]s","size":3072,"chunk_size":1024,"done":[0]}`},
		{"chunk out of the file", strings.Repeat("x", 3*1024), `{"sha256":"%[1]s","size":3072,"chunk_size":1024,"done":[7]}`},
		{"unreadable state", strings.Repeat("x", 3*1024), `{"sha256":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			smallRanges(t)
			s := newRangeServer(t, 3*1024)
			dir := t.TempDir()
			// None of these states may be trusted: every chunk is downloaded again.
			write(t, filepath.Join(dir, ".big.bin.part"), tc.part)
			write(t, filepath.Join(dir, ".big.bin.part.json"), fmt.Sprintf(tc.state, util.Sha256String(string(s.content)), strings.Repeat("0", 64)))

			r := downloadBig(t, s, dir, "--retries", "0")
			if r.err != nil {
				t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
			}
			checkBigFile(t, s, dir)
			if len(s.ranges) != 3 {
				t.Errorf("ranges = %v, want the 3 chunks", s.ranges)
			}
		})
	}
}

func TestDownloadRangesCorruptedPart(t *testing.T) {
	isolate(t)
	smallRanges(t)
	s := newRangeServer(t, 3*1024)
	dir := t.TempDir()
	// The right state, over a .part file whose first chunk is wrong.
	write(t, filepath.Join(dir, ".big.bin.part"), strings.Repeat("x", 3*1024))
	write(t, filepath.Join(dir, ".big.bin.part.json"), fmt.Sprintf(`{"sha256":"%s","size":3072,"chunk_size":1024,"done":[0]}`, util.Sha256String(string(s.content))))

	r := downloadBig(t, s, dir, "--retries", "0")
	if r.err == nil || !strings.Contains(r.err.Error(), "sha256 mismatch") {
		t.Fatalf("err = %v", r.err)
	}
	for _, leftover := range []string{".big.bin.part", ".big.bin.part.json"} {
		if _, err := os.Stat(filepath.Join(dir, leftover)); err == nil {
			t.Errorf("%s kept after a sha256 mismatch", leftover)
		}
	}
	if r = downloadBig(t, s, dir, "--retries", "0"); r.err != nil {
		t.Fatalf("the next download: %v", r.err)
	}
	checkBigFile(t, s, dir)
}

func TestDownloadRangesRefused(t *testing.T) {
	isolate(t)
	smallRanges(t)
	s := newRangeServer(t, 3*1024)
	s.noRanges = true
	dir := t.TempDir()

	r := downloadBig(t, s, dir, "--retries", "0", "-v")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	checkBigFile(t, s, dir)
	if !strings.Contains(r.stderr, "downloaded in one piece") {
		t.Errorf("stderr = %s", r.stderr)
	}
}

func TestDownloadRangesServerError(t *testing.T) {
	isolate(t)
	smallRanges(t)
	s := newRangeServer(t, 3*1024)
	s.rangeStatus = http.StatusInternalServerError
	dir := t.TempDir()

	r := downloadBig(t, s, dir, "--retries", "1")
	if r.err == nil || !strings.Contains(r.err.Error(), "download big.bin: [HTTP 500") {
		t.Fatalf("err = %v", r.err)
	}
	if got := len(s.ranges); got < 2 {
		t.Errorf("%d requests: a 500 deserves a new attempt", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "big.bin")); err == nil {
		t.Error("big.bin written after a failure")
	}
}

func TestDownloadConnectionsFlag(t *testing.T) {
	isolate(t)
	for _, value := range []string{"0", "17"} {
		r := run(t, "download", "billing", "--connections", value)
		if r.err == nil || !strings.Contains(r.err.Error(), "--connections must be between 1 and 16, not "+value) {
			t.Errorf("--connections %s: err = %v", value, r.err)
		}
	}
}

func TestContentRangeStart(t *testing.T) {
	for header, want := range map[string]int64{"bytes 10-19/100": 10, "bytes 0-0/*": 0} {
		if got, ok := contentRangeStart(header); !ok || got != want {
			t.Errorf("contentRangeStart(%q) = %d, %v", header, got, ok)
		}
	}
	for _, header := range []string{"", "items 1-2/3", "bytes x-2/3", "bytes 12"} {
		if _, ok := contentRangeStart(header); ok {
			t.Errorf("contentRangeStart(%q) accepted", header)
		}
	}
}

func TestDownloadRangesInterrupted(t *testing.T) {
	isolate(t)
	smallRanges(t)
	s := newRangeServer(t, 40*1024)
	dir := t.TempDir()
	cfg := &config.Config{AppUntypedConfig: config.AppUntypedConfig{Server: config.ServerConf{BaseUrl: s.URL}}}
	printer := logging.NewPrinter(io.Discard, io.Discard, logging.Options{NoColor: true})
	d := newDownloaderCmd(cfg, printer, &pdFlags{connections: 2}, "billing", "1.2.0")
	artifact := releaseArtifact{Name: "big.bin", Size: int64(len(s.content)), Sha256: util.Sha256String(string(s.content))}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	partPath, size, checksum, resumedBytes, err := d.fetchRanges(ctx, artifact, dir, newProgressBar(io.Discard, "big.bin", false))
	if err == nil {
		t.Fatalf("an interrupted download succeeded: %s, %d bytes, sha256 %s, %d resumed", partPath, size, checksum, resumedBytes)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".big.bin.part.json")); statErr != nil {
		t.Errorf("no resume state after an interruption: %v", statErr)
	}
}

func TestHashSectionStopsWhenInterrupted(t *testing.T) {
	part := filepath.Join(t.TempDir(), "part")
	write(t, part, strings.Repeat("x", 3<<20))
	file, err := os.Open(part)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	transfer := &rangeTransfer{part: file, size: 3 << 20}

	hasher := sha256.New()
	if err := transfer.hashSection(context.Background(), hasher, 0, 3<<20); err != nil || hex.EncodeToString(hasher.Sum(nil)) != util.Sha256String(strings.Repeat("x", 3<<20)) {
		t.Fatalf("hash of the whole file: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := transfer.hashSection(ctx, sha256.New(), 0, 3<<20); err == nil {
		t.Error("an interrupted hash went on")
	}
}

func TestTransferThreshold(t *testing.T) {
	for mb, want := range map[int]int64{1: 1 << 20, 2048: 2 << 30, config.MaxTransferThresholdMB: 1 << 50} {
		if got, enabled := transferThreshold(mb); got != want || !enabled {
			t.Errorf("transferThreshold(%d) = %d, %t, want %d, true", mb, got, enabled, want)
		}
	}
	if _, enabled := transferThreshold(0); enabled {
		t.Error("a threshold of 0 must disable the transfer")
	}
}

func TestDownloadRangesDisabled(t *testing.T) {
	isolate(t)
	smallRanges(t)
	t.Setenv("LOCAL_REGISTRY_TRANSFER_DOWNLOAD_RANGES_THRESHOLD_MB", "0")
	s := newRangeServer(t, 10*1024+300)
	dir := t.TempDir()

	r := downloadBig(t, s, dir, "--retries", "0")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	checkBigFile(t, s, dir)
	if len(s.ranges) != 1 || s.ranges[0] != "" {
		t.Errorf("ranges = %v, want one GET of the whole file", s.ranges)
	}
}

func TestDownloadRangesRefusals(t *testing.T) {
	for _, tc := range []struct {
		status   int
		want     string
		attempts int
	}{
		{http.StatusNotFound, "not found on the server", 1},
		{http.StatusForbidden, "disk failure", 1},
		{http.StatusTooManyRequests, "HTTP 429", 2},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			isolate(t)
			smallRanges(t)
			s := newRangeServer(t, 1024)
			s.rangeStatus = tc.status
			dir := t.TempDir()

			r := downloadBig(t, s, dir, "--retries", "1", "--connections", "1")
			if r.err == nil || !strings.Contains(r.err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", r.err, tc.want)
			}
			if len(s.ranges) != tc.attempts {
				t.Errorf("%d requests, want %d", len(s.ranges), tc.attempts)
			}
		})
	}
}

func TestDownloadRangesShiftedContentRange(t *testing.T) {
	isolate(t)
	smallRanges(t)
	s := newRangeServer(t, 3*1024)
	s.shiftedRanges = true
	dir := t.TempDir()

	r := downloadBig(t, s, dir, "--retries", "0", "-v")
	if r.err != nil {
		t.Fatalf("%v\nstderr: %s", r.err, r.stderr)
	}
	checkBigFile(t, s, dir)
	if !strings.Contains(r.stderr, "the server does not serve ranges") || !slices.Contains(s.ranges, "") {
		t.Errorf("a Content-Range out of place must fall back to one GET: ranges %v\n%s", s.ranges, r.stderr)
	}
}

func TestDownloadRangesPartNotWritable(t *testing.T) {
	isolate(t)
	smallRanges(t)
	s := newRangeServer(t, 3*1024)
	dir := t.TempDir()
	// A directory, not empty, where the .part file goes: it cannot be removed nor opened.
	write(t, filepath.Join(dir, ".big.bin.part", "keep"), "x")

	r := downloadBig(t, s, dir, "--retries", "0")
	if r.err == nil || !strings.Contains(r.err.Error(), ".big.bin.part") {
		t.Fatalf("err = %v", r.err)
	}
	if len(s.ranges) != 0 {
		t.Errorf("ranges = %v, downloaded without a .part file", s.ranges)
	}
}
