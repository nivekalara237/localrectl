package cli

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
	"time"
)

// liveBar returns a bar drawn as on a terminal, with a clock moved by hand.
func liveBar(color bool) (*progressBar, *bytes.Buffer, *time.Time) {
	var out bytes.Buffer
	now := time.Unix(0, 0)
	b := newProgressBar(&out, "[1/2] a.zip", color)
	b.live = true
	b.now = func() time.Time { return now }
	b.created, b.start = now, now
	return b, &out, &now
}

// finalLine is the pattern of the final line of label: its size, a time, a speed, then mark.
func finalLine(label, size, mark string) *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta(label) + ` +` + regexp.QuoteMeta(size) + ` +\d+(ms|\.\d\ds) +[\d.]+ (B|KiB|MiB|GiB)/s  ` + regexp.QuoteMeta(mark))
}

func TestBar(t *testing.T) {
	for _, tc := range []struct {
		done, total int64
		want        string
	}{
		{0, 100, ">" + strings.Repeat(" ", 29)},
		{37, 100, strings.Repeat("=", 10) + ">" + strings.Repeat(" ", 19)},
		{100, 100, strings.Repeat("=", 30)},
		{150, 100, strings.Repeat("=", 30)},
	} {
		if got := bar(tc.done, tc.total); got != tc.want {
			t.Errorf("bar(%d, %d) = %q, want %q", tc.done, tc.total, got, tc.want)
		}
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{
		0:          "0 B",
		1023:       "1023 B",
		1024:       "1.0 KiB",
		11_848_909: "11.3 MiB",
		3 << 30:    "3.0 GiB",
		1 << 40:    "1.0 TiB",
		5 << 50:    "5120.0 TiB",
	} {
		if got := humanBytes(n); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestProgressLive(t *testing.T) {
	b, out, now := liveBar(false)
	b.Update(0, 1000)
	*now = now.Add(time.Second)
	b.Update(370, 1000)

	lines := strings.Split(out.String(), "\r")
	last := lines[len(lines)-1]
	want := "[1/2] a.zip  " + strings.Repeat("=", 10) + ">" + strings.Repeat(" ", 19) + "  37%  370 B/1000 B  370 B/s" + clearLine
	if last != want {
		t.Errorf("line = %q\nwant   %q", last, want)
	}

	b.Update(1000, 1000)
	b.Done()
	if want := "\r[1/2] a.zip      1000 B    1.00s      1000 B/s  ✓" + clearLine + "\n"; !strings.HasSuffix(out.String(), want) {
		t.Errorf("final line = %q\nwant         %q", out.String(), want)
	}
}

func TestProgressThrottled(t *testing.T) {
	b, out, now := liveBar(false)
	b.Update(0, 1000)
	*now = now.Add(10 * time.Millisecond)
	b.Update(10, 1000)
	b.Update(20, 1000)
	if n := strings.Count(out.String(), "\r"); n != 1 {
		t.Errorf("%d redraws within %s, want 1", n, progressInterval)
	}
	b.Update(1000, 1000)
	if n := strings.Count(out.String(), "\r"); n != 2 {
		t.Errorf("the last update is not drawn: %d redraws", n)
	}
}

func TestProgressColors(t *testing.T) {
	b, out, _ := liveBar(true)
	b.Update(0, 10)
	if !strings.Contains(out.String(), ansiCyan+">") || !strings.Contains(out.String(), ansiBold+"   0%"+ansiReset) {
		t.Errorf("running line = %q", out.String())
	}
	b.Fail()
	if !strings.Contains(out.String(), ansiRed+"✗"+ansiReset) {
		t.Errorf("failed line = %q", out.String())
	}

	b, out, _ = liveBar(true)
	b.Update(10, 10)
	b.Done()
	final := out.String()[strings.LastIndex(out.String(), "\r"):]
	if !strings.Contains(final, ansiGreen+"✓"+ansiReset) || strings.Contains(final, "=") {
		t.Errorf("done line = %q: the mark in green, without the bar", final)
	}
}

func TestProgressUnknownSize(t *testing.T) {
	b, out, now := liveBar(false)
	b.Update(0, -1)
	*now = now.Add(time.Second)
	b.Update(2048, -1)
	if !strings.HasSuffix(out.String(), "\r[1/2] a.zip  2.0 KiB  2.0 KiB/s"+clearLine) {
		t.Errorf("line = %q", out.String())
	}
}

func TestProgressNotLive(t *testing.T) {
	var out bytes.Buffer
	b := newProgressBar(&out, "[1/1] a.zip", true)
	b.Update(0, 2048)
	b.Update(2048, 2048)
	if out.Len() != 0 {
		t.Errorf("drawn off a terminal: %q", out.String())
	}
	b.Done()
	b.Fail()
	if got := out.String(); !finalLine("[1/1] a.zip", "2.0 KiB", ansiGreen+"✓"+ansiReset+"\n").MatchString(got) || strings.Contains(got, "\r") {
		t.Errorf("final line = %q", got)
	}

	out.Reset()
	b = newProgressBar(&out, "[1/1] b.zip", false)
	b.Update(512, -1)
	b.Fail()
	if got := out.String(); !finalLine("[1/1] b.zip", "512 B", "✗\n").MatchString(got) {
		t.Errorf("failed line = %q", got)
	}

	out.Reset()
	b = newProgressBar(&out, "[1/1] c.zip", false)
	b.Update(512, 4096)
	b.Fail()
	if got := out.String(); !finalLine("[1/1] c.zip", "4.0 KiB", "✗\n").MatchString(got) {
		t.Errorf("failed line = %q: the size of the file, not the bytes sent", got)
	}
}

func TestProgressRetryRestarts(t *testing.T) {
	b, _, now := liveBar(false)
	b.Update(0, 100)
	*now = now.Add(5 * time.Second)
	b.Update(50, 100)
	b.Update(0, 100)
	if !b.start.Equal(*now) || b.done != 0 {
		t.Errorf("a restart keeps start=%v done=%d", b.start, b.done)
	}
}

func TestIsTerminal(t *testing.T) {
	if isTerminal(&bytes.Buffer{}) {
		t.Error("a buffer is a terminal")
	}
}

func TestTransferLabel(t *testing.T) {
	names := []string{"NOTICE", "localrectl_0.2.0_windows_arm64.zip"}
	width := nameWidth(names)
	for _, tc := range []struct {
		number, total int
		name, want    string
	}{
		{1, 11, "NOTICE", "[ 1/11] NOTICE                            "},
		{10, 11, "localrectl_0.2.0_windows_arm64.zip", "[10/11] localrectl_0.2.0_windows_arm64.zip"},
		{3, 3, "a.txt", "[3/3] a.txt                             "},
	} {
		if got := transferLabel(tc.number, tc.total, tc.name, width); got != tc.want {
			t.Errorf("transferLabel(%d, %d, %s) = %q, want %q", tc.number, tc.total, tc.name, got, tc.want)
		}
	}
	if got := transferLabel(1, 1, "a.txt", 0); got != "[1/1] a.txt" {
		t.Errorf("without width = %q", got)
	}
}

func TestNameWidthAndFitName(t *testing.T) {
	long := strings.Repeat("a", 30) + "_" + strings.Repeat("b", 30)
	if got := nameWidth([]string{"a", long}); got != maxNameWidth {
		t.Errorf("nameWidth = %d, want the bound %d", got, maxNameWidth)
	}
	if got := nameWidth([]string{"é.txt"}); got != 5 {
		t.Errorf("nameWidth counts bytes: %d", got)
	}
	got := fitName(long, maxNameWidth)
	if want := strings.Repeat("a", 19) + "…" + strings.Repeat("b", 20); got != want {
		t.Errorf("fitName = %q, want %q", got, want)
	}
	if got := fitName("abc", 1); got != "abc" {
		t.Errorf("fitName with width 1 = %q", got)
	}
}

func TestHumanDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                                      "0ms",
		340 * time.Millisecond:                 "340ms",
		1840 * time.Millisecond:                "1.84s",
		65 * time.Second:                       "1m05s",
		61*time.Minute + 2*time.Second:         "61m02s",
		999*time.Millisecond + time.Nanosecond: "999ms",
	} {
		if got := humanDuration(d); got != want {
			t.Errorf("humanDuration(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestSummaryText(t *testing.T) {
	durationMs := int64(1840)
	sent := summary{Total: 11, TotalSize: 52_322_304, Status: "PUBLISHED", Version: "1.1.0", Product: "larges-files", DurationMs: &durationMs}
	if got := sent.text(); got != "larges-files 1.1.0: PUBLISHED, 11 files (49.9 MiB) in 1.84s" {
		t.Errorf("text = %q", got)
	}
	sent.Status, sent.DurationMs = "DRY-RUN", nil
	if got := sent.text(); got != "larges-files 1.1.0: DRY-RUN, 11 files (49.9 MiB)" {
		t.Errorf("text without duration = %q", got)
	}

	downloaded := downloadSummary{Product: "billing", Version: "1.2.0", Dir: "/opt/billing", TotalSize: 2048,
		Files: []downloadedFile{{}, {}}, DurationMs: &durationMs}
	if got := downloaded.text(); got != "billing 1.2.0: 2 files (2.0 KiB, 1.84s) in /opt/billing" {
		t.Errorf("download text = %q", got)
	}
	downloaded.DryRun, downloaded.DurationMs = true, nil
	if got := downloaded.text(); got != "billing 1.2.0: 2 files (2.0 KiB) in /opt/billing (dry run)" {
		t.Errorf("download dry run text = %q", got)
	}
}
