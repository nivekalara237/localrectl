package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nivekalara237/localrectl/internal/auth"
	"github.com/nivekalara237/localrectl/internal/httpclient"
)

// sessionRetryWait is the wait before the first new attempt of a part; it doubles at each one.
// A variable, so tests do not wait.
var sessionRetryWait = time.Second

// maxSessionConnections bounds the connections of all the upload sessions of one publish:
// --parallel files, each over --connections connections.
const maxSessionConnections = 32

const (
	capabilitiesEndpoint    = "capabilities"
	sessionsEndpoint        = "%s/artifacts/%s/uploads"
	sessionEndpoint         = "%s/artifacts/%s/uploads/%s"
	sessionPartEndpoint     = "%s/artifacts/%s/uploads/%s/parts/%d"
	sessionCompleteEndpoint = "%s/artifacts/%s/uploads/%s/complete"
)

var (
	// errSessionLost tells that the server no longer has the upload session: purged or unknown.
	errSessionLost = errors.New("the upload session is gone")
	// errSessionBusy is a 409 that passes: a part or the completion of the session in progress.
	errSessionBusy = errors.New("the upload session is busy")
)

// serverCapabilities is the part of GET /capabilities the client reads.
type serverCapabilities struct {
	Uploads struct {
		Sessions    bool  `json:"sessions"`
		PartSize    int64 `json:"part_size"`
		MaxParts    int64 `json:"max_parts"`
		MaxFileSize int64 `json:"max_file_size"`
	} `json:"uploads"`
}

// uploadSession is an upload session, as the server describes it.
type uploadSession struct {
	UploadID   string `json:"upload_id"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	PartSize   int64  `json:"part_size"`
	PartsCount int    `json:"parts_count"`
	Parts      []struct {
		Number int `json:"number"`
	} `json:"parts"`
}

// partLength returns the size of the part number: PartSize, but the last one.
func (s *uploadSession) partLength(number int) int64 {
	return min(s.PartSize, s.Size-int64(number-1)*s.PartSize)
}

// uploadState is what the client keeps of an upload session, to resume it: it applies only
// to the same file, unchanged since.
type uploadState struct {
	UploadID string    `json:"upload_id"`
	Size     int64     `json:"size"`
	ModTime  time.Time `json:"mtime"`
}

// sessionError is a request of an upload session the server answered with status.
type sessionError struct {
	status int
	err    error
}

func (e *sessionError) Error() string { return e.err.Error() }
func (e *sessionError) Unwrap() error { return e.err }

// sessionPart is a part read from the file, waiting to be sent.
type sessionPart struct {
	number int
	data   []byte
}

// capabilities returns what the server accepts, read once. An older server, without
// GET /capabilities, accepts no session.
func (p *publishCmd) capabilities(ctx context.Context) serverCapabilities {
	p.capabilitiesOnce.Do(func() {
		resp, err := p.cfg.HttpClient().Get(ctx, capabilitiesEndpoint, nil)
		if err != nil {
			p.log.DebugContext(ctx, "no capabilities: upload sessions are not used", "error", err)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&p.serverCaps) != nil {
			p.log.DebugContext(ctx, "no capabilities: upload sessions are not used", "status", resp.StatusCode)
			p.serverCaps = serverCapabilities{}
			return
		}
		uploads := p.serverCaps.Uploads
		p.log.DebugContext(ctx, "capabilities", "sessions", uploads.Sessions, "part_size", humanBytes(uploads.PartSize),
			"max_parts", uploads.MaxParts, "max_file_size", humanBytes(uploads.MaxFileSize))
	})
	return p.serverCaps
}

// usesSession tells whether the file name, of size bytes, is sent by an upload session: a
// large file of two parts or more, to a server that accepts sessions, unless the server reads
// it on receipt.
func (p *publishCmd) usesSession(ctx context.Context, name string, size int64) (bool, error) {
	threshold, enabled := p.sessionThreshold()
	notUsed := func(reason string) (bool, error) {
		p.log.DebugContext(ctx, "upload session not used", "file", name, "size", humanBytes(size), "threshold", humanBytes(threshold), "reason", reason)
		return false, nil
	}
	if !enabled {
		return notUsed("disabled: transfer.upload-session-threshold-mb is 0")
	}
	if size < threshold {
		return notUsed("smaller than transfer.upload-session-threshold-mb")
	}
	if putOnlyFile(name) {
		return notUsed("the server reads this file on receipt")
	}
	uploads := p.capabilities(ctx).Uploads
	if !uploads.Sessions {
		return notUsed("the server accepts no upload session")
	}
	if uploads.MaxFileSize > 0 && size > uploads.MaxFileSize {
		return false, fmt.Errorf("%s is %s: the server accepts files up to %s", name, humanBytes(size), humanBytes(uploads.MaxFileSize))
	}
	if p.sessionPartsCount(ctx, size) < 2 {
		return notUsed("a single part: a PUT sends it with fewer requests")
	}
	p.log.DebugContext(ctx, "upload session used", "file", name, "size", humanBytes(size), "threshold", humanBytes(threshold))
	return true, nil
}

// sessionThreshold returns the size from which a file is sent by an upload session, in parts
// over --connections connections, and false when the sessions are disabled: the setting
// transfer.upload-session-threshold-mb.
func (p *publishCmd) sessionThreshold() (int64, bool) {
	return transferThreshold(p.cfg.Transfer.UploadSessionThresholdMB)
}

// putOnlyFile reports a file the server reads when it receives it: always sent with a PUT.
func putOnlyFile(name string) bool {
	return name == productCardName || name == changelogName || name == "artifacts.json" || name == "metadata.json"
}

// sessionPartsCount returns how many parts the server cuts a file of size bytes into, as it
// does: parts of part_size, larger when the file would need more than max_parts.
func (p *publishCmd) sessionPartsCount(ctx context.Context, size int64) int64 {
	uploads := p.capabilities(ctx).Uploads
	partSize := max(uploads.PartSize, 1)
	if uploads.MaxParts > 0 {
		partSize = max(partSize, (size+uploads.MaxParts-1)/uploads.MaxParts)
	}
	return (size + partSize - 1) / partSize
}

// uploadSession sends the file at path by an upload session, and draws its progress under
// label. A session the server lost is opened again, once.
func (p *publishCmd) uploadSession(ctx context.Context, label, name, path string, info os.FileInfo) error {
	progress := &sharedProgress{progress: p.progress(label), total: info.Size()}
	err := p.sendSession(ctx, name, path, info, progress)
	if errors.Is(err, errSessionLost) {
		p.log.InfoContext(ctx, "the upload session is gone: a new one is opened", "file", name)
		progress.reset()
		err = p.sendSession(ctx, name, path, info, progress)
	}
	if err != nil {
		if p.pFlags.ifExists == skip && errors.Is(err, errAlreadyPublished) {
			progress.Skip()
		} else {
			progress.Fail()
		}
		return fmt.Errorf("upload %s: %w", name, err)
	}
	progress.Done()
	return nil
}

// sendSession resumes the session of a former publish of the same file, or opens one, sends
// the parts the server misses, then completes the session.
func (p *publishCmd) sendSession(ctx context.Context, name, path string, info os.FileInfo, progress *sharedProgress) error {
	statePath, err := p.uploadStatePath(name, path)
	if err != nil {
		return err
	}
	session, received, err := p.resumeOrOpen(ctx, statePath, name, info)
	if err != nil {
		return err
	}
	if len(received) > 0 {
		p.log.InfoContext(ctx, "upload resumed", "file", name, "parts", len(received), "of", session.PartsCount)
	}
	checksum, sent, err := p.sendParts(ctx, session, received, path, progress)
	if err == nil {
		err = p.completeSession(ctx, session, checksum)
	}
	if err != nil {
		p.endSession(ctx, session, statePath, err)
		return err
	}
	_ = os.Remove(statePath)
	p.totalSize.Add(sent)
	return nil
}

// uploadStatePath returns the file that keeps the session of name, the file at path, for this
// server, product and version: in ~/.lr/uploads.
func (p *publishCmd) uploadStatePath(name, path string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	key := sha256.Sum256([]byte(strings.Join([]string{p.cfg.Server.BaseUrl, p.pName, p.pFlags.version, name, absPath}, "\n")))
	return filepath.Join(home, ".lr", "uploads", hex.EncodeToString(key[:16])+".json"), nil
}

// resumeOrOpen returns the session kept for this file when the file has not changed and the
// server still has it, with the parts it received; otherwise a new session.
func (p *publishCmd) resumeOrOpen(ctx context.Context, statePath, name string, info os.FileInfo) (*uploadSession, map[int]bool, error) {
	var state uploadState
	if data, err := os.ReadFile(statePath); err == nil && json.Unmarshal(data, &state) == nil &&
		state.Size == info.Size() && state.ModTime.Equal(info.ModTime()) {
		session := &uploadSession{}
		err := p.sessionCall(ctx, http.MethodGet, fmt.Sprintf(sessionEndpoint, p.pName, p.pFlags.version, state.UploadID), &httpclient.RequestOptions{}, session)
		if err == nil && session.Name == name && session.Size == info.Size() {
			received := map[int]bool{}
			for _, part := range session.Parts {
				received[part.Number] = true
			}
			return session, received, nil
		}
		if err != nil && !errors.Is(err, errSessionLost) {
			return nil, nil, err
		}
	}

	session := &uploadSession{}
	err := p.sessionCall(ctx, http.MethodPost, fmt.Sprintf(sessionsEndpoint, p.pName, p.pFlags.version),
		&httpclient.RequestOptions{Body: map[string]any{"name": name, "size": info.Size()}}, session)
	if err != nil {
		return nil, nil, err
	}
	if session.PartsCount < 1 || session.PartSize < 1 || session.Size != info.Size() {
		return nil, nil, fmt.Errorf("the server opened an invalid upload session: %d parts of %d bytes", session.PartsCount, session.PartSize)
	}
	data, err := json.Marshal(uploadState{UploadID: session.UploadID, Size: info.Size(), ModTime: info.ModTime()})
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		return nil, nil, err
	}
	return session, nil, os.WriteFile(statePath, data, 0o600)
}

// sendParts reads the file once, in order: it hashes the whole file meanwhile, and gives the
// parts the server misses to --connections senders. At most --connections + 1 parts are in
// memory. It returns the sha256 of the file and the bytes sent.
func (p *publishCmd) sendParts(ctx context.Context, session *uploadSession, received map[int]bool, path string, progress *sharedProgress) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = file.Close() }()
	// The client is created on its first use: once, before the senders share it.
	p.cfg.HttpClient()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	workers := max(1, min(p.pFlags.connections, session.PartsCount-len(received)))
	p.log.DebugContext(ctx, "upload session", "file", session.Name, "upload_id", session.UploadID, "part_size", humanBytes(session.PartSize),
		"parts", session.PartsCount, "to_send", session.PartsCount-len(received), "connections", workers)
	buffers := make(chan []byte, workers+1)
	for range workers + 1 {
		buffers <- nil // allocated on first use
	}
	jobs := make(chan sessionPart)
	var sent atomic.Int64
	var group sync.WaitGroup
	for range workers {
		group.Go(func() {
			for part := range jobs {
				if ctx.Err() == nil {
					if err := p.sendPart(ctx, session, part, progress); err != nil {
						cancel(err)
					} else {
						sent.Add(int64(len(part.data)))
					}
				}
				buffers <- part.data[:cap(part.data)]
			}
		})
	}

	hasher := sha256.New()
	readErr := func() error {
		for number := 1; number <= session.PartsCount; number++ {
			var buffer []byte
			select {
			case buffer = <-buffers:
			case <-ctx.Done():
				return nil
			}
			if buffer == nil {
				buffer = make([]byte, session.PartSize)
			}
			data := buffer[:session.partLength(number)]
			if _, err := io.ReadFull(file, data); err != nil {
				buffers <- buffer
				return fmt.Errorf("read %s: %w", path, err)
			}
			hasher.Write(data)
			if received[number] {
				progress.add(int64(len(data)))
				buffers <- buffer
				continue
			}
			select {
			case jobs <- sessionPart{number: number, data: data}:
			case <-ctx.Done():
				buffers <- buffer
				return nil
			}
		}
		return nil
	}()
	close(jobs)
	group.Wait()

	if readErr != nil {
		return "", sent.Load(), readErr
	}
	if err := context.Cause(ctx); err != nil {
		return "", sent.Load(), err
	}
	return hex.EncodeToString(hasher.Sum(nil)), sent.Load(), nil
}

// sendPart sends one part with its sha256. A network failure, a 5xx, a 429, a busy session or
// a sha256 the server found wrong deserve a new attempt, up to --retries times.
func (p *publishCmd) sendPart(ctx context.Context, session *uploadSession, part sessionPart, progress *sharedProgress) error {
	sum := sha256.Sum256(part.data)
	endpoint := fmt.Sprintf(sessionPartEndpoint, p.pName, p.pFlags.version, session.UploadID, part.number)
	for attempt := 0; ; attempt++ {
		var counted int64
		var started time.Time
		err := p.withConnection(ctx, func() error {
			started = time.Now()
			return p.sessionCall(ctx, http.MethodPut, endpoint, &httpclient.RequestOptions{
				Headers:       []httpclient.OptionParamItem{httpclient.NewRequestOption("X-Checksum-Sha256", hex.EncodeToString(sum[:]))},
				Body:          bytes.NewReader(part.data),
				ContentLength: int64(len(part.data)),
				UploadProgress: func(done, _ int64) {
					progress.add(done - counted)
					counted = done
				},
			}, nil)
		})
		if err == nil {
			elapsed := time.Since(started)
			p.log.DebugContext(ctx, "part sent", "part", part.number, "size", humanBytes(int64(len(part.data))),
				"duration", elapsed.Round(time.Millisecond), "speed", transferSpeed(int64(len(part.data)), elapsed), "attempts", attempt+1)
			return nil
		}
		progress.add(-counted)
		if !retryableSessionError(err) || attempt >= p.cfg.Retries || ctx.Err() != nil {
			return fmt.Errorf("part %d: %w", part.number, err)
		}
		p.log.DebugContext(ctx, "part retried", "part", part.number, "attempt", attempt+1, "error", err)
		select {
		case <-time.After(sessionRetryWait * time.Duration(1<<attempt)):
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// withConnection runs send once a connection of the publish is free.
func (p *publishCmd) withConnection(ctx context.Context, send func() error) error {
	select {
	case p.connectionSlots <- struct{}{}:
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	defer func() { <-p.connectionSlots }()
	return send()
}

func retryableSessionError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, errSessionLost) || errors.Is(err, errAlreadyPublished) {
		return false
	}
	var refused *sessionError
	if errors.As(err, &refused) {
		return errors.Is(err, errSessionBusy) || refused.status == http.StatusUnprocessableEntity ||
			refused.status == http.StatusTooManyRequests || refused.status >= 500
	}
	return true
}

// completeSession asks the server to assemble the file and check its sha256: the file then
// waits in staging, as after a PUT.
func (p *publishCmd) completeSession(ctx context.Context, session *uploadSession, checksum string) error {
	started := time.Now()
	err := p.sessionCall(ctx, http.MethodPost, fmt.Sprintf(sessionCompleteEndpoint, p.pName, p.pFlags.version, session.UploadID),
		&httpclient.RequestOptions{
			Body: map[string]string{"sha256": checksum},
			// The server reads the whole file to hash it: only ctx bounds the wait.
			DownloadProgress: func(int64, int64) {},
		}, nil)
	elapsed := time.Since(started).Round(time.Millisecond)
	if err != nil {
		p.log.DebugContext(ctx, "upload session not completed", "file", session.Name, "duration", elapsed, "error", err)
		return err
	}
	p.log.DebugContext(ctx, "upload session completed", "file", session.Name, "duration", elapsed)
	return nil
}

// endSession decides what remains of a session that failed. After a network failure, a 5xx or
// an interruption, the session and its state stay: the same command resumes it. A session the
// server lost leaves only its state to remove. Any other refusal is final: the session is
// abandoned on the server.
func (p *publishCmd) endSession(ctx context.Context, session *uploadSession, statePath string, err error) {
	var refused *sessionError
	switch {
	case errors.Is(err, errSessionLost):
		_ = os.Remove(statePath)
	case errors.Is(err, context.Canceled) || !errors.As(err, &refused) || refused.status == http.StatusTooManyRequests || refused.status >= 500:
		p.log.InfoContext(ctx, "the upload can be resumed: run the same command again", "file", session.Name)
	default:
		_ = os.Remove(statePath)
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if abortErr := p.sessionCall(abortCtx, http.MethodDelete, fmt.Sprintf(sessionEndpoint, p.pName, p.pFlags.version, session.UploadID),
			&httpclient.RequestOptions{}, nil); abortErr != nil {
			p.log.DebugContext(ctx, "upload session not abandoned: the server purges it", "error", abortErr)
		}
	}
}

// sessionCall sends a request of the upload sessions, with the credentials and without the
// retries of the client, and decodes a successful answer into out when given.
func (p *publishCmd) sessionCall(ctx context.Context, method, endpoint string, opts *httpclient.RequestOptions, out any) error {
	if err := requireCredentials(p.cfg.Auth()); err != nil {
		return err
	}
	opts.NoRetry = true
	resp, err := p.cfg.HttpClient().Do(ctx, method, endpoint, opts)
	if err != nil {
		if clientErr, ok := errors.AsType[*httpclient.ClientError](err); ok {
			return &sessionError{clientErr.StatusCode, err}
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if !httpclient.IsSuccess(resp) {
		return sessionRefusal(resp, p.cfg.Auth())
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// sessionRefusal explains a refused request of an upload session: a 404 is a session the
// server lost; a 409 is a published version, or a session busy for a moment.
func sessionRefusal(resp *http.Response, method auth.Method) error {
	switch resp.StatusCode {
	case http.StatusNotFound:
		return &sessionError{resp.StatusCode, errSessionLost}
	case http.StatusConflict:
		var body struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body)
		if strings.Contains(body.Error, "already published") {
			return &sessionError{resp.StatusCode, fmt.Errorf("%w: %s", errAlreadyPublished, body.Error)}
		}
		return &sessionError{resp.StatusCode, fmt.Errorf("%w: %s", errSessionBusy, body.Error)}
	}
	return &sessionError{resp.StatusCode, serverRefusal(resp, method)}
}
