package cli

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	progressWidth    = 30
	progressInterval = 100 * time.Millisecond
	// maxNameWidth bounds the name column of the progress lines, so a line fits in 100 columns.
	maxNameWidth = 40

	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"
	clearLine  = "\x1b[K"
)

// transferProgress draws the transfer of one file: a progressBar, or a line of an uploadBoard.
type transferProgress interface {
	Update(done, total int64)
	Done()
	Skip()
	Fail()
}

// progressBar draws the transfer of one file on one line, then its final line once it ends:
//
//	[ 2/11] linux.tar.gz   ===========>                   37%  4.2 MiB/11.3 MiB  1.8 MiB/s
//	[ 2/11] linux.tar.gz        11.3 MiB    6.21s     1.8 MiB/s  ✓
//
// On a terminal, the line is redrawn at most every progressInterval. Elsewhere (a CI, a
// redirection), only the final line is printed, so the log is not filled with \r.
type progressBar struct {
	w     io.Writer
	label string
	color bool
	live  bool
	// elapsed adds the time since the bar was created to the running line.
	elapsed bool

	created  time.Time
	start    time.Time
	last     time.Time
	done     int64
	total    int64
	finished bool

	now func() time.Time
}

func newProgressBar(w io.Writer, label string, color bool) *progressBar {
	b := &progressBar{w: w, label: label, color: color, live: isTerminal(w), total: -1, now: time.Now}
	b.created = b.now()
	b.start = b.created
	return b
}

// nameWidth returns the width of the name column for names: the longest, up to maxNameWidth.
func nameWidth(names []string) int {
	width := 0
	for _, name := range names {
		width = max(width, len([]rune(name)))
	}
	return min(width, maxNameWidth)
}

// transferLabel returns the label of the file number out of total: the counter padded to the
// width of total, then the name padded to width, or shortened in its middle when longer.
func transferLabel(number, total int, name string, width int) string {
	digits := len(strconv.Itoa(total))
	return fmt.Sprintf("[%*d/%d] %s", digits, number, total, fitName(name, width))
}

// fitName pads name to width, or shortens it in its middle with … when it is longer.
func fitName(name string, width int) string {
	runes := []rune(name)
	if width <= 1 {
		return name
	}
	if len(runes) > width {
		head := (width - 1) / 2
		tail := width - 1 - head
		return string(runes[:head]) + "…" + string(runes[len(runes)-tail:])
	}
	return name + strings.Repeat(" ", width-len(runes))
}

// humanDuration returns d in ms below a second, in s below a minute, else in m and s.
func humanDuration(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

// transferSpeed returns size bytes over elapsed, as "4.2 MiB/s"; nothing without elapsed time.
func transferSpeed(size int64, elapsed time.Duration) string {
	if elapsed <= 0 {
		return ""
	}
	return humanBytes(int64(float64(size)/elapsed.Seconds())) + "/s"
}

// isTerminal tells whether w is a character device, a terminal: no new dependency for that.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// Update records the progress; it is a util.ProgressFunc. A restart from 0 (a retry) restarts
// the speed too.
func (b *progressBar) Update(done, total int64) {
	if b.finished {
		return
	}
	now := b.now()
	if done == 0 {
		b.start = now
	}
	b.done, b.total = done, total
	if !b.live || (now.Sub(b.last) < progressInterval && done != total) {
		return
	}
	b.last = now
	_, _ = fmt.Fprint(b.w, "\r"+b.line(ansiCyan)+clearLine)
}

// Done draws the final line in green, with ✓.
func (b *progressBar) Done() {
	b.finish(ansiGreen, "✓", b.size())
}

// Skip draws the final line in yellow, with –: the server already has the version, and the
// command still succeeds (--if-exists skip).
func (b *progressBar) Skip() {
	b.finish(ansiYellow, "–", b.size())
}

// Fail draws the final line in red, with ✗: the size of the file, and the speed of the bytes
// sent before the failure.
func (b *progressBar) Fail() {
	b.finish(ansiRed, "✗", b.done)
}

// size returns the size of the file: its total when known, else the bytes transferred.
func (b *progressBar) size() int64 {
	if b.total >= 0 {
		return b.total
	}
	return b.done
}

// finish draws the final line: the size of the file, the time since the bar was created,
// retries included, and the speed of the sent bytes over that time.
func (b *progressBar) finish(color, mark string, sent int64) {
	if b.finished {
		return
	}
	b.finished = true
	elapsed := b.now().Sub(b.created)
	line := fmt.Sprintf("%s  %10s  %7s  %12s  %s", b.label, humanBytes(b.size()), humanDuration(elapsed), transferSpeed(sent, elapsed), b.paint(color, mark))
	if b.live {
		line = "\r" + line + clearLine
	}
	_, _ = fmt.Fprint(b.w, line+"\n")
}

// line returns the running line, with the bar in color. Without a known total, it shows the
// bytes and the speed only.
func (b *progressBar) line(color string) string {
	var sb strings.Builder
	sb.WriteString(b.label)
	sb.WriteString("  ")
	if b.total > 0 {
		pct := b.done * 100 / b.total
		sb.WriteString(b.paint(color, bar(b.done, b.total)))
		sb.WriteString(b.paint(ansiBold, fmt.Sprintf(" %3d%%", pct)))
		_, _ = fmt.Fprintf(&sb, "  %s/%s", humanBytes(b.done), humanBytes(b.total))
	} else {
		sb.WriteString(humanBytes(b.done))
	}
	if elapsed := b.now().Sub(b.start).Seconds(); elapsed > 0 {
		_, _ = fmt.Fprintf(&sb, "  %s/s", humanBytes(int64(float64(b.done)/elapsed)))
	}
	if b.elapsed {
		sb.WriteString("  ")
		sb.WriteString(humanDuration(b.now().Sub(b.created)))
	}
	return sb.String()
}

func (b *progressBar) paint(color, s string) string {
	if !b.color || s == "" {
		return s
	}
	return color + s + ansiReset
}

// bar returns "=====>     " on progressWidth characters, all "=" once done reaches total.
func bar(done, total int64) string {
	filled := int(min(done, total) * progressWidth / total)
	if filled >= progressWidth {
		return strings.Repeat("=", progressWidth)
	}
	if filled == 0 {
		return ">" + strings.Repeat(" ", progressWidth-1)
	}
	return strings.Repeat("=", filled-1) + ">" + strings.Repeat(" ", progressWidth-filled)
}

// humanBytes returns n in B, KiB, MiB, GiB or TiB.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value := float64(n) / unit
	for _, suffix := range []string{"KiB", "MiB", "GiB", "TiB"} {
		if value < unit || suffix == "TiB" {
			return fmt.Sprintf("%.1f %s", value, suffix)
		}
		value /= unit
	}
	return ""
}

// sharedProgress is the progress of one file that several goroutines transfer: it adds the
// bytes of each one.
type sharedProgress struct {
	mu       sync.Mutex
	progress transferProgress
	done     int64
	total    int64
}

// add records n more bytes transferred; n is negative for bytes to send again.
func (s *sharedProgress) add(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done += n
	s.progress.Update(s.done, s.total)
}

// reset starts the progress again from 0.
func (s *sharedProgress) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = 0
	s.progress.Update(0, s.total)
}

func (s *sharedProgress) Done() { s.progress.Done() }
func (s *sharedProgress) Skip() { s.progress.Skip() }
func (s *sharedProgress) Fail() { s.progress.Fail() }

// uploadBoard draws the transfers of files sent at the same time: the final line of each file
// as it ends and, under them on a terminal, one live line for all the files:
//
//	[ 3/12] linux.tar.gz     4.6 MiB    1.52s     3.0 MiB/s  ✓
//	[5/12 files]  ===========>                   37%  9.9 MiB/26.9 MiB  3.1 MiB/s  2.30s
//
// Elsewhere (a CI, a redirection), only the final lines are printed.
type uploadBoard struct {
	mu      sync.Mutex
	w       io.Writer
	color   bool
	overall *progressBar
	files   int
	ended   int
	sent    int64
}

func newUploadBoard(w io.Writer, color bool, files int, totalSize int64) *uploadBoard {
	board := &uploadBoard{w: w, color: color, files: files}
	board.overall = newProgressBar(w, board.label(), color)
	board.overall.total = totalSize
	board.overall.elapsed = true
	return board
}

// label returns the label of the live line: the files ended out of all.
func (b *uploadBoard) label() string {
	return fmt.Sprintf("[%d/%d files]", b.ended, b.files)
}

// track returns the progress of one file, drawn on the board under label.
func (b *uploadBoard) track(label string) *boardLine {
	bar := newProgressBar(b.w, label, b.color)
	bar.live = false
	return &boardLine{board: b, bar: bar}
}

// redraw draws the live line again, at once.
func (b *uploadBoard) redraw() {
	if b.overall.live {
		_, _ = fmt.Fprint(b.w, "\r"+b.overall.line(ansiCyan)+clearLine)
	}
}

// close clears the live line, once every transfer has ended.
func (b *uploadBoard) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.overall.live {
		_, _ = fmt.Fprint(b.w, "\r"+clearLine)
	}
}

// boardLine is the progress of one file of an uploadBoard.
type boardLine struct {
	board *uploadBoard
	bar   *progressBar
}

// Update records the progress of the file, and adds it to the live line. A restart from 0 (a
// retry) takes back the bytes sent before.
func (l *boardLine) Update(done, total int64) {
	board := l.board
	board.mu.Lock()
	defer board.mu.Unlock()
	if l.bar.finished {
		return
	}
	board.sent += done - l.bar.done
	l.bar.Update(done, total)
	board.overall.Update(board.sent, board.overall.total)
}

func (l *boardLine) Done() {
	l.end(l.bar.Done)
}

func (l *boardLine) Skip() {
	l.end(l.bar.Skip)
}

func (l *boardLine) Fail() {
	l.end(l.bar.Fail)
}

// end prints the final line of the file above the live line.
func (l *boardLine) end(finish func()) {
	board := l.board
	board.mu.Lock()
	defer board.mu.Unlock()
	if l.bar.finished {
		return
	}
	if board.overall.live {
		_, _ = fmt.Fprint(board.w, "\r"+clearLine)
	}
	finish()
	board.ended++
	board.overall.label = board.label()
	board.redraw()
}
