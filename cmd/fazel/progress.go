package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"fazel/internal/build"
	"golang.org/x/sys/unix"
)

type progress struct {
	start   time.Time
	verbose bool
	plain   bool
	width   int
	cancel  chan struct{}
	stopped chan struct{}

	mu      sync.Mutex
	phase   string
	total   int
	done    atomic.Int64
	active  []*activity
	running map[string]time.Time
	fetched int
}

type activity struct {
	label    string
	transfer *build.Transfer
}

func (o *options) progressFlags(f *flag.FlagSet) {
	f.BoolVar(&o.showProgress, "progress", false, "Show progress even in CI or redirected logs")
	f.BoolVar(&o.noProgress, "no-progress", false, "Hide live progress")
	f.BoolVar(&o.quiet, "quiet", false, "Hide progress and summaries")
	f.BoolVar(&o.verbose, "verbose", false, "Log downloads, actions and timings")
}

func (o *options) progress(phase string) *progress {
	if o.quiet || (o.stats && !o.verbose && !o.showProgress) {
		return nil
	}
	size, err := unix.IoctlGetWinsize(int(os.Stderr.Fd()), unix.TIOCGWINSZ)
	terminal := err == nil && os.Getenv("TERM") != "dumb" && os.Getenv("CI") == ""
	if !terminal && !o.verbose && (!o.showProgress || o.noProgress) {
		return nil
	}
	p := &progress{start: time.Now(), verbose: o.verbose, plain: !terminal || o.verbose, width: 80}
	if terminal && size.Col > 0 {
		p.width = int(size.Col)
	}
	p.Phase(phase, 0)
	if !o.noProgress && (p.plain || p.width >= 32) {
		p.cancel, p.stopped = make(chan struct{}), make(chan struct{})
		go p.spin()
	}
	return p
}

func (p *progress) spin() {
	defer close(p.stopped)
	const clear = "\r\x1b[2K"
	frames := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
	// Warm builds often finish before the first frame.
	delay := 200 * time.Millisecond
	if p.plain {
		delay = 5 * time.Second
	}
	tick := time.NewTicker(delay)
	defer tick.Stop()
	for i := 0; ; i++ {
		select {
		case <-p.cancel:
			if !p.plain && i > 0 {
				fmt.Fprint(os.Stderr, clear)
			}
			return
		case <-tick.C:
			if i == 0 && !p.plain {
				tick.Reset(90 * time.Millisecond)
			}
			line := p.line()
			if p.plain {
				fmt.Fprintln(os.Stderr, line)
			} else {
				fmt.Fprintf(os.Stderr, "%s%c %s", clear, frames[i%len(frames)], line)
			}
		}
	}
}

func byteSize(n int64) string {
	if n >= 1<<20 {
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
	if n >= 1<<10 {
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func (p *progress) line() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	label, suffix := p.phase, ""
	if p.total > 0 {
		label += fmt.Sprintf(" %d/%d", p.done.Load(), p.total)
	}
	// Prefer the oldest active download over short, overlapping work.
	// When workers finish out of order, fall back to the current activity.
	if len(p.active) > 0 && len(p.running) > 0 {
		// Keep action counts and the oldest rule message visible as
		// shorter actions start and finish in other workers.
		label += " " + p.active[0].label
	} else if n := len(p.active); n != 0 {
		label = p.active[n-1].label
		downloads := 0
		for _, a := range p.active {
			if t := a.transfer; t != nil {
				downloads++
				if downloads == 1 {
					label = a.label
					suffix = " " + byteSize(t.Received.Load())
					if total := t.Total.Load(); total > 0 {
						suffix += "/" + byteSize(total)
					}
				}
			}
		}
		if downloads > 1 {
			suffix += fmt.Sprintf(" (+%d)", downloads-1)
		}
		if downloads > 0 && p.fetched > 0 && (p.plain || p.width >= 80) {
			suffix += fmt.Sprintf(" · %d fetched", p.fetched)
		}
	} else if len(p.running) > 0 {
		var name string
		var oldest time.Time
		for key, started := range p.running {
			if oldest.IsZero() || started.Before(oldest) {
				name, oldest = key, started
			}
		}
		label += " " + strings.TrimPrefix(name, "fazel-bin/")
	}
	suffix += fmt.Sprintf("  %.1fs", time.Since(p.start).Seconds())
	if !p.plain {
		// Leave room for the spinner and avoid wrapping into a second row.
		limit := p.width - 3
		if len(suffix) > limit-10 {
			suffix = fmt.Sprintf(" %.1fs", time.Since(p.start).Seconds())
		}
		if room := limit - len(suffix); len(label) > room {
			cut := max(0, room-3)
			for cut > 0 && !utf8.RuneStart(label[cut]) {
				cut--
			}
			label = label[:cut] + "..."
		}
	}
	return label + suffix
}

// Wait for the last frame to clear before printing errors or starting a child.
func (p *progress) stop() {
	if p != nil && p.cancel != nil {
		close(p.cancel)
		<-p.stopped
		p.cancel = nil
	}
}

func plural(n int, noun string) string {
	if n == 1 {
		return noun
	}
	return noun + "s"
}

func (p *progress) Phase(name string, total int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.phase, p.total = name, total
	p.done.Store(0)
	if p.plain {
		if total > 0 {
			fmt.Fprintf(os.Stderr, "%s (%d)\n", name, total)
		} else {
			fmt.Fprintln(os.Stderr, name)
		}
	}
}

// Starlark's report_progress is free-form text. Keep it on a single
// terminal line and don't interpret escape sequences from dependencies.
func singleLine(label string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, label)
}

func (p *progress) begin(a *activity) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.active = append(p.active, a)
	if p.plain && (p.verbose || a.transfer != nil || strings.HasPrefix(a.label, "Extracting ")) {
		fmt.Fprintln(os.Stderr, a.label)
	}
}

func (p *progress) end(a *activity, fetched bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := slices.Index(p.active, a)
	p.active = slices.Delete(p.active, i, i+1)
	if fetched {
		p.fetched++
	}
}

func (p *progress) Activity(label string) func() {
	a := &activity{label: singleLine(label)}
	p.begin(a)
	return func() { p.end(a, false) }
}

func (p *progress) Download(name string, transfer *build.Transfer) func(error) {
	a := &activity{label: "Fetching " + name, transfer: transfer}
	p.begin(a)
	return func(err error) {
		p.end(a, err == nil)
		if p.plain && err == nil {
			fmt.Fprintf(os.Stderr, "Fetched %s (%s)\n", name, byteSize(transfer.Received.Load()))
		}
	}
}

func (p *progress) Advance() { p.done.Add(1) }

func (p *progress) Started(output string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running == nil {
		p.running = make(map[string]time.Time)
	}
	p.running[output] = time.Now()
}

func (p *progress) Completed(output, status string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.running, output)
	done := p.done.Add(1)
	if p.verbose {
		fmt.Fprintf(os.Stderr, "[%d/%d] %s %s\n", done, p.total, status, output)
	}
}

func (p *progress) Flush() { p.stop() }

func (p *progress) Running(program string) {
	p.stop()
	fmt.Fprintln(os.Stderr, "Running", program)
}

func (p *progress) summary(command string, s build.Stats) {
	if p.verbose {
		fmt.Fprintf(os.Stderr, "Analysis %s (cache hit: %t), inputs %s, execution %s\n",
			time.Duration(s.AnalysisUS)*time.Microsecond, s.AnalysisHit,
			time.Duration(s.InputsUS)*time.Microsecond, time.Duration(s.ExecutionUS)*time.Microsecond)
	}
	label := "Build complete"
	switch command {
	case "run":
		return
	case "test":
		label = "Tests passed"
	}
	elapsed := time.Since(p.start)
	if elapsed < time.Millisecond {
		elapsed = elapsed.Round(time.Microsecond)
	} else {
		elapsed = elapsed.Round(time.Millisecond)
	}
	fmt.Fprintf(os.Stderr, "%s in %s · Actions: %d executed, %d cached\n",
		label, elapsed, s.ExecutedActions, s.ActionHits)
}
