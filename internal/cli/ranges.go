package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nivekalara237/localrectl/internal/httpclient"
)

// rangeChunkSize is the size of the ranges of a large file, downloaded over --connections
// connections and resumed after a failure. Variables, so tests use small files.
var (
	rangeChunkSize int64 = 64 << 20
	// rangeRetryWait is the wait before the first new attempt of a range; it doubles at each one.
	rangeRetryWait = time.Second
)

// errRangesRefused tells that the server answered a range with the whole file (200), or refused
// it (416): the file is downloaded again in one piece.
var errRangesRefused = errors.New("ranges refused by the server")

// resumeState is the state of a download by ranges, kept beside its .part file: the chunks
// already written. It applies only to the same file: same sha256, size and chunk size.
type resumeState struct {
	Sha256    string `json:"sha256"`
	Size      int64  `json:"size"`
	ChunkSize int64  `json:"chunk_size"`
	Done      []int  `json:"done"`
}

// rangeTransfer is the download of one file by ranges.
type rangeTransfer struct {
	d         *downloaderCmd
	name      string
	endpoint  string
	part      *os.File
	statePath string
	size      int64
	chunks    int
	resumable bool

	mu       sync.Mutex
	state    resumeState
	done     []bool
	progress *progressBar
	received int64
	advanced chan struct{}
}

// fetchRanges downloads artifact into destDir by ranges, over --connections connections, and
// returns the path of its .part file, its size and its sha256. The chunks written survive a
// failure: the next download of the same file asks only for the others, unless --no-resume.
// A server that does not serve ranges gets the file in one piece, as fetchFile does.
func (d *downloaderCmd) fetchRanges(ctx context.Context, artifact releaseArtifact, destDir string, progress *progressBar) (partPath string, size int64, checksum string, resumedBytes int64, err error) {
	partPath = filepath.Join(destDir, "."+artifact.Name+".part")
	transfer := &rangeTransfer{
		d:         d,
		name:      artifact.Name,
		endpoint:  fmt.Sprintf(productUploadEndpoint, d.productName, d.version, artifact.Name),
		statePath: partPath + ".json",
		size:      artifact.Size,
		chunks:    int((artifact.Size + rangeChunkSize - 1) / rangeChunkSize),
		resumable: !d.flags.noResume && artifact.Sha256 != "",
		progress:  progress,
		advanced:  make(chan struct{}, 1),
	}
	if !transfer.resumable {
		d.tempPaths = append(d.tempPaths, partPath, transfer.statePath)
	}
	if err := transfer.open(partPath, artifact.Sha256); err != nil {
		return "", 0, "", 0, err
	}
	resumedBytes = transfer.received
	if resumedBytes > 0 {
		d.log.InfoContext(ctx, "download resumed", "file", artifact.Name, "bytes", resumedBytes)
	}

	checksum, err = transfer.run(ctx)
	if closeErr := transfer.part.Close(); err == nil {
		err = closeErr
	}
	if errors.Is(err, errRangesRefused) {
		d.log.InfoContext(ctx, "the server does not serve ranges: the file is downloaded in one piece", "file", artifact.Name)
		forgetResume(partPath)
		partPath, size, checksum, err = d.fetchFile(ctx, artifact.Name, destDir, progress)
		return partPath, size, checksum, 0, err
	}
	if err != nil {
		return "", 0, "", 0, fmt.Errorf("download %s: %w", artifact.Name, err)
	}
	return partPath, artifact.Size, checksum, resumedBytes, nil
}

// thresholdUnit is the unit of the transfer thresholds of the config file: a MiB. Tests count
// them in KiB, to use small files.
var thresholdUnit int64 = 1 << 20

// rangesThreshold returns the size from which a file is downloaded by ranges, and false when
// the ranges are disabled: the setting transfer.download-ranges-threshold-mb.
func (d *downloaderCmd) rangesThreshold() (int64, bool) {
	return transferThreshold(d.cfg.Transfer.DownloadRangesThresholdMB)
}

// transferThreshold returns the threshold of mb MiB in bytes, and false when the transfer is
// disabled: 0.
func transferThreshold(mb int) (int64, bool) {
	if mb <= 0 {
		return 0, false
	}
	return int64(mb) * thresholdUnit, true
}

// forgetResume removes the .part file at partPath, if any, and its resume state.
func forgetResume(partPath string) {
	_ = os.Remove(partPath)
	_ = os.Remove(partPath + ".json")
}

// open opens the .part file, sized to the file, and loads the resume state when it describes
// the same file and the .part file has its size. Otherwise, the download starts again.
func (t *rangeTransfer) open(partPath, sha256Hex string) error {
	fresh := resumeState{Sha256: strings.ToLower(sha256Hex), Size: t.size, ChunkSize: rangeChunkSize}
	t.state = fresh
	t.done = make([]bool, t.chunks)
	if t.resumable {
		if saved, ok := t.loadState(partPath, fresh.Sha256); ok {
			t.state = saved
		}
	}
	if len(t.state.Done) == 0 {
		t.state = fresh
		_ = os.Remove(partPath)
	}
	part, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := part.Truncate(t.size); err != nil {
		_ = part.Close()
		return err
	}
	t.part = part
	for _, index := range t.state.Done {
		t.done[index] = true
		t.received += t.chunkLength(index)
	}
	return nil
}

// loadState reads the resume state of partPath, and tells whether it applies to this file, of
// sha256 sha256Hex.
func (t *rangeTransfer) loadState(partPath, sha256Hex string) (resumeState, bool) {
	var saved resumeState
	data, err := os.ReadFile(t.statePath)
	if err != nil || json.Unmarshal(data, &saved) != nil {
		return resumeState{}, false
	}
	info, err := os.Stat(partPath)
	if err != nil || info.Size() != t.size {
		return resumeState{}, false
	}
	if saved.Sha256 != sha256Hex || saved.Size != t.size || saved.ChunkSize != rangeChunkSize {
		return resumeState{}, false
	}
	for _, index := range saved.Done {
		if index < 0 || index >= t.chunks {
			return resumeState{}, false
		}
	}
	return saved, true
}

// saveState writes the resume state atomically: a temporary file renamed over it.
func (t *rangeTransfer) saveState() error {
	if !t.resumable {
		return nil
	}
	data, err := json.Marshal(t.state)
	if err != nil {
		return err
	}
	tmp := t.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, t.statePath)
}

// chunkLength returns the size of the chunk index: rangeChunkSize, but the last one.
func (t *rangeTransfer) chunkLength(index int) int64 {
	start := int64(index) * rangeChunkSize
	return min(rangeChunkSize, t.size-start)
}

// run downloads the missing chunks over the connections, while a reader hashes the file as its
// start fills up. The first failure stops the other chunks.
func (t *rangeTransfer) run(ctx context.Context) (string, error) {
	var missing []int
	for index, done := range t.done {
		if !done {
			missing = append(missing, index)
		}
	}
	t.progress.Update(t.received, t.size)
	// The client is created on its first use: once, before the connections share it.
	t.d.cfg.HttpClient()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	hashed := make(chan hashResult, 1)
	go func() { hashed <- t.hashInOrder(ctx) }()

	jobs := make(chan int)
	var group sync.WaitGroup
	for range max(1, min(t.d.flags.connections, len(missing))) {
		group.Go(func() {
			for index := range jobs {
				if ctx.Err() != nil {
					continue
				}
				if err := t.fetchChunk(ctx, index); err != nil {
					cancel(err)
				}
			}
		})
	}
feed:
	for _, index := range missing {
		select {
		case jobs <- index:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	group.Wait()

	if err := context.Cause(ctx); err != nil {
		<-hashed
		return "", err
	}
	result := <-hashed
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	return result.checksum, result.err
}

type hashResult struct {
	checksum string
	err      error
}

// hashInOrder hashes the .part file from its start, up to the first chunk not written yet,
// each time a chunk is written, until the whole file is hashed.
func (t *rangeTransfer) hashInOrder(ctx context.Context) hashResult {
	hasher := sha256.New()
	var hashedUpTo int64
	for {
		readyUpTo := t.writtenFromStart()
		if readyUpTo > hashedUpTo {
			if err := t.hashSection(ctx, hasher, hashedUpTo, readyUpTo); err != nil {
				return hashResult{err: err}
			}
			hashedUpTo = readyUpTo
		}
		if hashedUpTo == t.size {
			return hashResult{checksum: hex.EncodeToString(hasher.Sum(nil))}
		}
		select {
		case <-t.advanced:
		case <-ctx.Done():
			return hashResult{err: ctx.Err()}
		}
	}
}

// writtenFromStart returns the bytes written without a gap from the start of the file.
func (t *rangeTransfer) writtenFromStart() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	index := slices.Index(t.done, false)
	if index < 0 {
		return t.size
	}
	return int64(index) * rangeChunkSize
}

// hashSection hashes the bytes from to to of the .part file, 1 MiB at a time, and stops when
// ctx is done: the end of a large file can take seconds to hash.
func (t *rangeTransfer) hashSection(ctx context.Context, hasher hash.Hash, from, to int64) error {
	buffer := make([]byte, 1<<20)
	for offset := from; offset < to; {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		n, err := t.part.ReadAt(buffer[:min(int64(len(buffer)), to-offset)], offset)
		hasher.Write(buffer[:n])
		offset += int64(n)
		if err != nil && (!errors.Is(err, io.EOF) || offset != to) {
			return err
		}
	}
	return nil
}

// fetchChunk downloads the chunk index. A connection cut in the middle is taken up where it
// stopped, up to --retries times, after a wait that doubles at each attempt.
func (t *rangeTransfer) fetchChunk(ctx context.Context, index int) error {
	start := int64(index) * rangeChunkSize
	end := start + t.chunkLength(index) - 1
	offset := start
	retries := t.d.cfg.Retries
	for attempt := 0; ; attempt++ {
		written, err := t.fetchRange(ctx, offset, end)
		offset += written
		if err == nil {
			return t.chunkDone(index)
		}
		if !retryableRangeError(err) || attempt >= retries || ctx.Err() != nil {
			return err
		}
		t.d.log.DebugContext(ctx, "range retried", "file", t.name, "from", offset, "to", end, "attempt", attempt+1, "error", err)
		select {
		case <-time.After(rangeRetryWait * time.Duration(1<<attempt)):
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// rangeError is a failure of a range the server answered: a new attempt helps only on a 5xx
// or a 429.
type rangeError struct {
	status int
	err    error
}

func (e *rangeError) Error() string { return e.err.Error() }
func (e *rangeError) Unwrap() error { return e.err }

func retryableRangeError(err error) bool {
	if errors.Is(err, errRangesRefused) || errors.Is(err, context.Canceled) {
		return false
	}
	var refused *rangeError
	if errors.As(err, &refused) {
		return refused.status == http.StatusTooManyRequests || refused.status >= 500
	}
	return true
}

// fetchRange writes the bytes from offset to end of the file at their place in the .part
// file, and returns how many were written, even on a failure.
func (t *rangeTransfer) fetchRange(ctx context.Context, offset, end int64) (int64, error) {
	var lastDone int64
	resp, err := t.d.cfg.HttpClient().Get(ctx, t.endpoint, &httpclient.RequestOptions{
		Headers: []httpclient.OptionParamItem{
			httpclient.NewRequestOption("Range", fmt.Sprintf("bytes=%d-%d", offset, end)),
			// Never gzip: the bytes must be the ones of the file, at their offset.
			httpclient.NewRequestOption("Accept-Encoding", "identity"),
		},
		// A stream is never cached, and only ctx stops it.
		DownloadProgress: func(done, _ int64) {
			t.addReceived(done - lastDone)
			lastDone = done
		},
		NoRetry: true,
	})
	if err != nil {
		var clientErr *httpclient.ClientError
		if errors.As(err, &clientErr) {
			return 0, &rangeError{clientErr.StatusCode, err}
		}
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK, http.StatusRequestedRangeNotSatisfiable:
		return 0, errRangesRefused
	case http.StatusNotFound:
		return 0, &rangeError{resp.StatusCode, errors.New("not found on the server")}
	default:
		return 0, &rangeError{resp.StatusCode, serverRefusal(resp, t.d.cfg.Auth())}
	}
	if from, ok := contentRangeStart(resp.Header.Get("Content-Range")); !ok || from != offset {
		return 0, errRangesRefused
	}

	want := end - offset + 1
	written, err := io.CopyBuffer(io.NewOffsetWriter(t.part, offset), io.LimitReader(resp.Body, want), make([]byte, 1<<20))
	if err == nil && written < want {
		err = io.ErrUnexpectedEOF
	}
	return written, err
}

// contentRangeStart returns the first byte of a Content-Range header: "bytes 10-19/100" gives 10.
func contentRangeStart(header string) (int64, bool) {
	spec, ok := strings.CutPrefix(header, "bytes ")
	if !ok {
		return 0, false
	}
	first, _, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, false
	}
	start, err := strconv.ParseInt(first, 10, 64)
	return start, err == nil
}

// addReceived adds n bytes to the progress of the file.
func (t *rangeTransfer) addReceived(n int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.received += n
	t.progress.Update(t.received, t.size)
}

// chunkDone records the chunk index as written, saves the resume state and wakes the hashing.
func (t *rangeTransfer) chunkDone(index int) error {
	t.mu.Lock()
	t.done[index] = true
	t.state.Done = append(t.state.Done, index)
	err := t.saveState()
	t.mu.Unlock()
	select {
	case t.advanced <- struct{}{}:
	default:
	}
	return err
}
