package jitdiff

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// A request and its response on a worker's stdin and stdout, one JSON
// object per line.
type request struct {
	ID  int64  `json:"id"`
	Src string `json:"src"`
}

type response struct {
	ID int64      `json:"id"`
	T  Transcript `json:"t"`
	// Exit: the worker stops after this response (a program it could not
	// stop still runs in it); the driver starts a new one.
	Exit bool `json:"exit,omitempty"`
}

// ErrHardLimit is what Serve returns after a program ran past its hard
// limit: the program still runs, so the worker process must exit.
var ErrHardLimit = errors.New("jitdiff: a program ran past its hard limit; the worker exits")

// hardLimit is how long Serve waits for a program before it gives up on
// it: the interrupt (Options.Limit) stops a program at its next check,
// and a builtin that runs long without one is not stopped by it.
// Array.prototype.join over nested arrays checks no interrupt in a realm
// with no memory limit: a FuzzJITDiff program ran for minutes in the
// interpreter that way. The answer must come back within Go's fuzzing
// deadline of 10 s per input for three modes at JITDIFF_LIMIT=2s.
func hardLimit(lim time.Duration) time.Duration { return lim + lim/2 }

// Serve is a worker: it runs the programs it reads from r and writes their
// transcripts to w until r ends. The JIT's switches are the process's. A
// program that has not ended at its hard limit gets an "interrupted"
// transcript (Transcript.TimedOut) and Serve returns ErrHardLimit: the
// caller exits the process.
func Serve(r io.Reader, w io.Writer, opts Options) error {
	dec := json.NewDecoder(bufio.NewReaderSize(r, 1<<20))
	bw := bufio.NewWriter(w)
	enc := json.NewEncoder(bw)
	hard := hardLimit(opts.withDefaults().Limit)
	for {
		var req request
		if err := dec.Decode(&req); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		done := make(chan Transcript, 1)
		go func() { done <- Run(req.Src, opts) }()
		resp := response{ID: req.ID}
		select {
		case resp.T = <-done:
		case <-time.After(hard):
			resp.T = Transcript{Kind: "interrupted", Error: fmt.Sprintf("%s (%v): the program did not stop at its interrupt", hardInterrupt, hard), Nanos: hard.Nanoseconds()}
			resp.Exit = true
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
		if err := bw.Flush(); err != nil {
			return err
		}
		if resp.Exit {
			return ErrHardLimit
		}
	}
}

// Mode is a way of running programs: a name and the JIT's switches.
type Mode struct {
	Name string
	Env  []string // MOEJS_JIT* settings; the worker inherits no others
}

// Modes returns the modes by name: interp (the JIT off), jit0 and jit1
// (threshold 0, MOEJS_JIT_OPT 0 and 1), and tier (threshold tier, OPT 1:
// functions compiled while they run, after tier calls or back edges). The
// modes with the D tier (OPT 1) set MOEJS_JIT_STRICT=1: a panic of its
// region compiler, which a program would otherwise only pay for in speed,
// fails the run.
func Modes(names []string, tier int) ([]Mode, error) {
	var ms []Mode
	for _, n := range names {
		switch n {
		case "interp":
			ms = append(ms, Mode{n, []string{"MOEJS_JIT=0"}})
		case "jit0":
			ms = append(ms, Mode{n, []string{"MOEJS_JIT=1", "MOEJS_JIT_THRESHOLD=0", "MOEJS_JIT_OPT=0"}})
		case "jit1":
			ms = append(ms, Mode{n, []string{"MOEJS_JIT=1", "MOEJS_JIT_THRESHOLD=0", "MOEJS_JIT_OPT=1", "MOEJS_JIT_STRICT=1"}})
		case "tier":
			ms = append(ms, Mode{n, []string{"MOEJS_JIT=1", fmt.Sprintf("MOEJS_JIT_THRESHOLD=%d", tier), "MOEJS_JIT_OPT=1", "MOEJS_JIT_STRICT=1"}})
		default:
			return nil, fmt.Errorf("jitdiff: no mode %q (interp, jit0, jit1, tier)", n)
		}
	}
	return ms, nil
}

// Worker is a child process that serves programs in one mode.
type Worker struct {
	Mode    Mode
	argv    []string
	extra   []string
	timeout time.Duration

	cmd    *exec.Cmd
	stdin  io.WriteCloser
	dec    *json.Decoder
	stderr *tail
	next   int64
	// Stats are what the workers printed to stderr when they exited
	// (MOEJS_JIT_STATS), most recent first.
	Stats []string
}

// NewWorker starts argv (the worker command) in mode m. extra are more
// environment settings (GOMAXPROCS, GOGC, GODEBUG); timeout bounds one
// program, past its own interrupt limit, before the worker is killed as hung.
func NewWorker(argv []string, m Mode, extra []string, timeout time.Duration) (*Worker, error) {
	w := &Worker{Mode: m, argv: argv, extra: extra, timeout: timeout}
	return w, w.start()
}

// workerEnv is the environment without the JIT's switches, with m's.
// MOEJS_JIT_STATS is not a switch of the mode: the parent's passes through,
// so "MOEJS_JIT_STATS=1 jitdiff ..." shows the workers' counters.
func workerEnv(m Mode, extra []string) []string {
	var env []string
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "MOEJS_JIT") && !strings.HasPrefix(e, "MOEJS_JIT_STATS=") {
			continue
		}
		env = append(env, e)
	}
	env = append(env, m.Env...)
	return append(env, extra...)
}

func (w *Worker) start() error {
	cmd := exec.Command(w.argv[0], w.argv[1:]...)
	cmd.Env = workerEnv(w.Mode, w.extra)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	w.stderr = &tail{max: 64 << 10}
	cmd.Stderr = w.stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	w.cmd, w.stdin = cmd, stdin
	w.dec = json.NewDecoder(bufio.NewReaderSize(stdout, 1<<20))
	return nil
}

// Run runs src in the worker. A worker that dies or hangs gives a crash or
// hang transcript with the end of its stderr and is restarted.
func (w *Worker) Run(src string) Transcript {
	w.next++
	id := w.next
	start := time.Now()
	b, _ := json.Marshal(request{id, src})
	if _, err := w.stdin.Write(append(b, '\n')); err != nil {
		return w.died("crash", fmt.Sprintf("write: %v", err), start)
	}
	type got struct {
		r   response
		err error
	}
	ch := make(chan got, 1)
	go func() {
		var r response
		err := w.dec.Decode(&r)
		ch <- got{r, err}
	}()
	select {
	case g := <-ch:
		if g.err != nil {
			return w.died("crash", fmt.Sprintf("read: %v", g.err), start)
		}
		if g.r.ID != id {
			return w.died("crash", fmt.Sprintf("response %d to request %d", g.r.ID, id), start)
		}
		if g.r.Exit {
			// The worker exits after this one (ErrHardLimit).
			_ = w.stdin.Close()
			_ = w.cmd.Wait()
			if err := w.start(); err != nil {
				g.r.T.Detail += "\nrestart: " + err.Error()
			}
		}
		return g.r.T
	case <-time.After(w.timeout):
		_ = w.cmd.Process.Kill()
		<-ch
		return w.died("hang", fmt.Sprintf("no response in %v", w.timeout), start)
	}
}

func (w *Worker) died(kind, why string, start time.Time) Transcript {
	_ = w.cmd.Process.Kill()
	err := w.cmd.Wait()
	t := Transcript{Kind: kind, Error: kind, Detail: fmt.Sprintf("%s; %v\n%s", why, err, w.stderr.String()), Nanos: time.Since(start).Nanoseconds()}
	if serr := w.start(); serr != nil {
		t.Detail += "\nrestart: " + serr.Error()
	}
	return t
}

// Close ends the worker and keeps what it printed to stderr.
func (w *Worker) Close() error {
	_ = w.stdin.Close()
	done := make(chan error, 1)
	go func() { done <- w.cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		_ = w.cmd.Process.Kill()
		err = <-done
	}
	if s := strings.TrimSpace(w.stderr.String()); s != "" {
		w.Stats = append([]string{s}, w.Stats...)
	}
	return err
}

// tail keeps the last max bytes written to it.
type tail struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append(t.b[:0], t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}
