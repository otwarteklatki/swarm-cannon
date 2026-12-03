package orchestrator

// Serving the target's app for the UX steward.
//
// The steward looks at the running product, and its own shell is read-only,
// so the cannon starts the app itself, the way it runs `signals_command`
// for the product owner: the user's `steward.serve_command`, with "sh -c",
// in the worktree being looked at, on a loopback port the cannon chose. It
// waits until the app answers, hands back a base URL, and stops the app and
// everything it started when the caller is done, on every exit path.
//
// The contract a repository implements is five lines:
//
//   - the command listens on 127.0.0.1:$SC_UX_PORT and stays in the
//     foreground;
//   - $SC_UX_BASE_URL is http://127.0.0.1:$SC_UX_PORT;
//   - $SC_UX_ID is unique to this copy (letters, digits, "_"), for naming a
//     database or a data directory nothing else uses;
//   - $SC_UX_KIND says what the copy is for: audit, visual or demo;
//   - it prepares its own demo data, uses no real external service, and
//     exits on SIGTERM.
//
// One [AppServer] serves every copy of a run and holds them to
// `steward.max_servers` at once. Audits, visual reviews and `sc demo` ask
// for a copy through [AppServing], which is the seam a test fakes.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/proc"
	"github.com/otwarteklatki/swarm-cannon/internal/textsafe"
)

// ServeKind is what a served copy of the app is for. It reaches the serve
// command as SC_UX_KIND.
type ServeKind string

// Serve kinds.
const (
	// ServeAudit is a copy of the default branch for a steward audit.
	ServeAudit ServeKind = "audit"
	// ServeVisual is a copy of one bead's worktree for a visual review.
	ServeVisual ServeKind = "visual"
	// ServeDemo is a copy a person asked for with `sc demo`.
	ServeDemo ServeKind = "demo"
)

// The variables the serve command is given on top of the user's environment.
const (
	ServeEnvPort    = "SC_UX_PORT"
	ServeEnvBaseURL = "SC_UX_BASE_URL"
	ServeEnvID      = "SC_UX_ID"
	ServeEnvKind    = "SC_UX_KIND"
)

// serveHost is the only address a served copy listens on.
const serveHost = "127.0.0.1"

// Defaults of an [AppServer] whose options leave them out.
const (
	// DefaultServePollInterval is how often the ready path is asked for.
	DefaultServePollInterval = time.Second
	// DefaultServeGrace is how long a served app has to exit after SIGTERM
	// before its process group is killed.
	DefaultServeGrace = 5 * time.Second
	// ServeOutputTail is how much of the command's output a failure is
	// reported with: the last 4 KiB, from a line boundary.
	ServeOutputTail = 4 << 10
	// serveProbeTimeout bounds one request to the ready path.
	serveProbeTimeout = 5 * time.Second
	// serveOutputWindow is how much raw output is held while the app runs.
	// It is larger than the tail so that scrubbing and masking, which only
	// shorten text, still leave a full tail.
	serveOutputWindow = 4 * ServeOutputTail
)

// ServeRequest asks for one served copy of the target's app.
type ServeRequest struct {
	// Dir is the worktree to serve: the command's working directory.
	Dir string
	// Kind is what the copy is for.
	Kind ServeKind
}

// AppServing serves one copy of the target's app and returns once it
// answers. The copy runs until its Stop is called or ctx ends, whichever is
// first, so ctx is the life of whatever needs the app, not of the call.
// [*AppServer] is the real one; a test substitutes its own.
type AppServing interface {
	Serve(ctx context.Context, req ServeRequest) (*ServedApp, error)
}

// ServingFunc adapts a function to [AppServing].
type ServingFunc func(ctx context.Context, req ServeRequest) (*ServedApp, error)

// Serve implements [AppServing].
func (f ServingFunc) Serve(ctx context.Context, req ServeRequest) (*ServedApp, error) {
	return f(ctx, req)
}

// ServedApp is one running copy of the app.
type ServedApp struct {
	// BaseURL is where it answers: http://127.0.0.1:<port>, no trailing
	// slash. It is the one origin a browser looking at this copy may visit.
	BaseURL string
	// Port is the loopback port in BaseURL.
	Port int
	// ID is the copy's SC_UX_ID.
	ID string
	// Kind is what the copy is for.
	Kind ServeKind
	// Dir is the worktree it serves.
	Dir string

	stop   func()
	done   <-chan struct{}
	output func() string
	err    func() error
}

// NewServedApp builds a ServedApp that is not backed by a process, for a
// fake [AppServing]. stop is called once, by the first Stop; nil is allowed.
// The copy counts as running until then.
func NewServedApp(baseURL string, port int, id string, kind ServeKind, dir string, stop func()) *ServedApp {
	done := make(chan struct{})
	var once sync.Once
	return &ServedApp{
		BaseURL: baseURL, Port: port, ID: id, Kind: kind, Dir: dir,
		stop: func() {
			once.Do(func() {
				if stop != nil {
					stop()
				}
				close(done)
			})
		},
		done:   done,
		output: func() string { return "" },
		err:    func() error { return nil },
	}
}

// Stop stops the app and everything it started, and returns once it is
// gone: SIGTERM to its process group, the grace period, SIGKILL, and a
// sweep for anything that left the group. It is idempotent and safe to call
// from several goroutines, on a copy that has already died, and on nil.
func (a *ServedApp) Stop() {
	if a == nil || a.stop == nil {
		return
	}
	a.stop()
}

// Done is closed once the app's process is gone, whether it was stopped or
// died on its own.
func (a *ServedApp) Done() <-chan struct{} { return a.done }

// Output is the tail of what the command has printed so far, standard
// output and standard error together: at most [ServeOutputTail] bytes from
// a line boundary, with terminal controls scrubbed and secrets masked.
func (a *ServedApp) Output() string { return a.output() }

// Err says why the app is gone, once Done is closed: nil when it was
// stopped, and what it died of when nobody asked it to.
func (a *ServedApp) Err() error { return a.err() }

// ServeError is a copy of the app that did not come up. It never carries an
// approval of anything: whoever asked for the copy has nothing to look at.
type ServeError struct {
	// Command is the serve command, scrubbed and secret-masked.
	Command string
	// Dir is the worktree it ran in.
	Dir string
	// Reason is one line saying what went wrong.
	Reason string
	// Output is the tail of what the command printed (see
	// [ServedApp.Output]); empty when it printed nothing or never started.
	Output string
	// Err is the cause when there is one to unwrap: the context's error
	// when the wait was cancelled, the start error when sh did not start.
	Err error
}

// Error is the reason on one line; the output tail is in Output.
func (e *ServeError) Error() string {
	return "orchestrator: the app did not come up: " + e.Reason
}

// Unwrap exposes the cause.
func (e *ServeError) Unwrap() error { return e.Err }

// Detail is the reason followed by the output tail, for a message that has
// room for both.
func (e *ServeError) Detail() string {
	if strings.TrimSpace(e.Output) == "" {
		return e.Reason
	}
	return e.Reason + "\n\n" + e.Output
}

// ServeOptions configure an [AppServer].
type ServeOptions struct {
	// Command is `steward.serve_command`, run with "sh -c".
	Command string
	// ReadyPath is `steward.ready_path`; empty means "/".
	ReadyPath string
	// Timeout is `steward.serve_timeout`: how long a copy has from start to
	// its first 2xx. Zero means config.DefaultStewardServeTimeout's ten
	// minutes.
	Timeout time.Duration
	// MaxServers is `steward.max_servers`: how many copies run at once.
	// Anything below 1 means 1. Audits never hold more than one of them.
	MaxServers int
	// PollInterval is the time between two requests to the ready path;
	// zero means [DefaultServePollInterval].
	PollInterval time.Duration
	// Grace is how long a copy has to exit after SIGTERM; zero means
	// [DefaultServeGrace].
	Grace time.Duration
	// Filter is the run's secrets filter, applied to the command and its
	// output wherever they are reported; nil means the built-in patterns.
	Filter *agents.SecretFilter
	// Logger receives one line per copy started, ready and stopped; nil
	// means slog.Default().
	Logger *slog.Logger
}

// serveDefaultTimeout is the timeout of a server with none configured.
const serveDefaultTimeout = 10 * time.Minute

// errServeShutDown refuses a copy asked for after [AppServer.StopAll]: the
// run is on its way out and must not start an app it would then leave
// behind.
var errServeShutDown = errors.New("the app server is shut down: the run is stopping")

// AppServer serves copies of the target's app to the serve contract. One
// server belongs to one run: everything in the run that needs the app asks
// it, and it never runs more than MaxServers copies at once. It is safe for
// concurrent use.
type AppServer struct {
	opts   ServeOptions
	slots  chan struct{}
	audits chan struct{}

	mu     sync.Mutex
	ports  map[int]bool
	ids    map[string]bool
	live   map[*ServedApp]bool
	closed bool
}

// NewAppServer returns a server for the options. It starts nothing.
func NewAppServer(o ServeOptions) *AppServer {
	if o.ReadyPath == "" {
		o.ReadyPath = "/"
	}
	if o.Timeout <= 0 {
		o.Timeout = serveDefaultTimeout
	}
	if o.MaxServers < 1 {
		o.MaxServers = 1
	}
	if o.PollInterval <= 0 {
		o.PollInterval = DefaultServePollInterval
	}
	if o.Grace <= 0 {
		o.Grace = DefaultServeGrace
	}
	return &AppServer{
		opts:   o,
		slots:  make(chan struct{}, o.MaxServers),
		audits: make(chan struct{}, 1),
		ports:  map[int]bool{},
		ids:    map[string]bool{},
		live:   map[*ServedApp]bool{},
	}
}

var _ AppServing = (*AppServer)(nil)

// Serving is how many copies are running or starting now.
func (s *AppServer) Serving() int { return len(s.slots) }

// MaxServers is the most copies the server runs at once.
func (s *AppServer) MaxServers() int { return cap(s.slots) }

func (s *AppServer) log() *slog.Logger {
	if s.opts.Logger != nil {
		return s.opts.Logger
	}
	return slog.Default()
}

// Serve starts one copy of the app in req.Dir and returns once it answers
// 2xx on the ready path. It waits for a free slot first when MaxServers
// copies are already running. The copy lives until its Stop or until ctx
// ends. Every failure is a [*ServeError], and by then the copy is gone: a
// command that never became ready has been stopped like any other.
func (s *AppServer) Serve(ctx context.Context, req ServeRequest) (*ServedApp, error) {
	command := strings.TrimSpace(s.opts.Command)
	fail := func(reason string, cause error) *ServeError {
		return &ServeError{Command: s.clean(command), Dir: req.Dir, Reason: s.clean(reason), Err: cause}
	}
	switch {
	case command == "":
		return nil, fail("no steward.serve_command is configured", nil)
	case req.Dir == "":
		return nil, fail("no directory to serve was named", nil)
	case !serveKindValid(req.Kind):
		return nil, fail(fmt.Sprintf("%q is not a kind of served copy (audit, visual or demo)", string(req.Kind)), nil)
	}
	if info, err := os.Stat(req.Dir); err != nil || !info.IsDir() {
		return nil, fail(fmt.Sprintf("%s is not a directory to serve", req.Dir), err)
	}

	release, err := s.acquire(ctx, req.Kind)
	if errors.Is(err, errServeShutDown) {
		return nil, fail(err.Error(), err)
	}
	if err != nil {
		return nil, fail("stopped while waiting for a free server slot (steward.max_servers)", err)
	}
	port, id, err := s.reserve(req.Kind)
	if err != nil {
		release()
		return nil, fail("no free loopback port: "+err.Error(), err)
	}
	free := func() {
		s.unreserve(port, id)
		release()
	}

	base := "http://" + net.JoinHostPort(serveHost, strconv.Itoa(port))
	h, err := proc.Stream(ctx, s.spec(command, req, port, base, id))
	if err != nil {
		free()
		return nil, fail("the serve command could not start: "+err.Error(), err)
	}
	started := time.Now()

	tail := &serveTail{limit: serveOutputWindow}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for l := range h.Lines() {
			tail.add(l.Text)
		}
	}()
	// gone is closed once the process is reaped, its output is in, and its
	// slot, port and id are free again: nothing else may read the port as
	// free before that.
	gone := make(chan struct{})
	var (
		stopOnce sync.Once
		asked    bool // Stop was called; guarded by stopMu
		stopMu   sync.Mutex
		exitErr  error
	)
	app := &ServedApp{BaseURL: base, Port: port, ID: id, Kind: req.Kind, Dir: req.Dir, done: gone}
	app.output = func() string { return s.tail(tail) }
	app.err = func() error {
		select {
		case <-gone:
		default:
			return nil
		}
		stopMu.Lock()
		defer stopMu.Unlock()
		if asked {
			return nil
		}
		return exitErr
	}
	app.stop = func() {
		stopOnce.Do(func() {
			stopMu.Lock()
			asked = true
			stopMu.Unlock()
			h.Kill()
		})
		<-gone
	}
	s.track(app, true)
	go func() {
		_, werr := h.Wait()
		<-drained
		stopMu.Lock()
		exitErr = serveExit(werr)
		stopMu.Unlock()
		s.track(app, false)
		free()
		s.log().Info("served app stopped", slog.String("id", id), slog.String("kind", string(req.Kind)),
			slog.Duration("after", time.Since(started).Round(time.Millisecond)))
		close(gone)
	}()

	s.log().Info("serving the app", slog.String("id", id), slog.String("kind", string(req.Kind)),
		slog.String("dir", req.Dir), slog.String("url", base))
	if reason, cause := s.await(ctx, base, gone); reason != "" {
		// Read how it ended before stopping it: a command that died on its
		// own is reported by its exit, not by the stop that follows.
		var exit error
		select {
		case <-gone:
			stopMu.Lock()
			exit = exitErr
			stopMu.Unlock()
		default:
		}
		app.Stop()
		e := fail(reason, cause)
		if cause == nil && exit != nil {
			e.Reason = s.clean("the serve command exited before the app answered: " + exit.Error())
		}
		e.Output = app.Output()
		return nil, e
	}
	s.log().Info("the served app is ready", slog.String("id", id), slog.String("url", base),
		slog.Duration("after", time.Since(started).Round(time.Millisecond)))
	return app, nil
}

// StopAll stops every copy the server is still running and refuses new
// ones. A run calls it on the way out, so no app outlives the run that
// started it even when a caller lost track of one.
func (s *AppServer) StopAll() {
	s.mu.Lock()
	s.closed = true
	apps := make([]*ServedApp, 0, len(s.live))
	for a := range s.live {
		apps = append(apps, a)
	}
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, a := range apps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.Stop()
		}()
	}
	wg.Wait()
}

func (s *AppServer) track(a *ServedApp, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on {
		s.live[a] = true
		return
	}
	delete(s.live, a)
}

// acquire takes one of the MaxServers slots, and for an audit the one audit
// slot as well, waiting for both. The returned function gives them back.
func (s *AppServer) acquire(ctx context.Context, kind ServeKind) (release func(), err error) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil, errServeShutDown
	}
	audit := kind == ServeAudit
	if audit {
		select {
		case s.audits <- struct{}{}:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
	select {
	case s.slots <- struct{}{}:
	case <-ctx.Done():
		if audit {
			<-s.audits
		}
		return nil, context.Cause(ctx)
	}
	return func() {
		<-s.slots
		if audit {
			<-s.audits
		}
	}, nil
}

// reserve picks a loopback port nothing is listening on and an id, neither
// of which another copy of this server holds.
func (s *AppServer) reserve(kind ServeKind) (port int, id string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for range 20 {
		p, perr := serveFreePort()
		if perr != nil {
			return 0, "", perr
		}
		if s.ports[p] {
			continue
		}
		port = p
		break
	}
	if port == 0 {
		return 0, "", errors.New("every port the system offered is already taken by another served copy")
	}
	for {
		id = serveNewID(kind)
		if !s.ids[id] {
			break
		}
	}
	s.ports[port], s.ids[id] = true, true
	return port, id, nil
}

func (s *AppServer) unreserve(port int, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.ports, port)
	delete(s.ids, id)
}

// spec is how the serve command runs: "sh -c" in the worktree with the
// whole of the user's environment, like the signals command and the
// delivery check, so it finds the toolchains the user's shell has; plus the
// four SC_UX_ variables. Its process group is stopped politely, then
// killed, and whatever left the group is swept up afterwards.
func (s *AppServer) spec(command string, req ServeRequest, port int, base, id string) proc.Spec {
	var inherit []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		inherit = append(inherit, name)
	}
	return proc.Spec{
		Command:    "sh",
		Args:       []string{"-c", command},
		Dir:        req.Dir,
		InheritEnv: inherit,
		Env: map[string]string{
			ServeEnvPort:    strconv.Itoa(port),
			ServeEnvBaseURL: base,
			ServeEnvID:      id,
			ServeEnvKind:    string(req.Kind),
		},
		GracePeriod:     s.opts.Grace,
		ReapDescendants: true,
	}
}

// await polls the ready path until it answers 2xx. It returns an empty
// reason when it did, and otherwise why it gave up: the timeout, the
// process dying (cause nil, the caller reads the exit), or ctx ending.
func (s *AppServer) await(ctx context.Context, base string, gone <-chan struct{}) (reason string, cause error) {
	url := base + s.opts.ReadyPath
	client := &http.Client{
		Timeout: serveProbeTimeout,
		// The app must answer itself, on this address: a proxy from the
		// environment is not asked, and a redirect is not followed.
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	deadline := time.NewTimer(s.opts.Timeout)
	defer deadline.Stop()
	tick := time.NewTicker(s.opts.PollInterval)
	defer tick.Stop()
	last := "nothing was listening"
	for {
		ok, saw := serveProbe(ctx, client, url)
		if ok {
			return "", nil
		}
		if saw != "" {
			last = saw
		}
		select {
		case <-gone:
			if ctx.Err() != nil {
				// The context ending is what stopped it.
				return "stopped before the app answered", context.Cause(ctx)
			}
			return "the serve command exited before the app answered", nil
		case <-ctx.Done():
			return "stopped before the app answered", context.Cause(ctx)
		case <-deadline.C:
			return fmt.Sprintf("no 2xx from GET %s within %s (steward.serve_timeout); the last attempt: %s", url, s.opts.Timeout, last), nil
		case <-tick.C:
		}
	}
}

// serveProbe asks the ready path once. saw says what came back instead of a
// 2xx, in a few words.
func serveProbe(ctx context.Context, client *http.Client, url string) (ok bool, saw string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err.Error()
	}
	resp, err := client.Do(req)
	if err != nil {
		var ne net.Error
		switch {
		case errors.As(err, &ne) && ne.Timeout():
			return false, "it did not answer within " + serveProbeTimeout.String()
		case strings.Contains(err.Error(), "connection refused"):
			return false, "nothing was listening"
		}
		return false, err.Error()
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return true, ""
	}
	return false, "status " + strconv.Itoa(resp.StatusCode)
}

// clean scrubs one line of terminal controls and masks secrets in it.
func (s *AppServer) clean(line string) string {
	return s.opts.Filter.Text(textsafe.ScrubLine(line))
}

// tail turns the raw output window into what a failure is reported with:
// scrubbed with its lines kept, secret-masked, then cut to the tail at a
// line boundary, after masking so a mask can only shorten what is kept.
func (s *AppServer) tail(t *serveTail) string {
	clean := s.opts.Filter.Text(textsafe.ScrubBlock(t.String(), textsafe.Policy{Tab: "\t", ApplyCR: true}))
	out, _ := signalsTail(clean, ServeOutputTail)
	return strings.TrimRight(out, "\n")
}

// serveTail holds the last limit bytes of the lines a command printed.
type serveTail struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func (t *serveTail) add(line string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, line...)
	t.buf = append(t.buf, '\n')
	if len(t.buf) > 2*t.limit {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.limit:]...)
	}
}

func (t *serveTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.buf
	if len(b) > t.limit {
		b = b[len(b)-t.limit:]
	}
	return string(b)
}

// serveExit says in a few words how a serve command that nobody stopped
// ended; nil for a clean exit, which is still an app that is gone.
func serveExit(err error) error {
	if err == nil {
		return errors.New("exit status 0")
	}
	var ee *proc.ExitError
	if errors.As(err, &ee) {
		switch {
		case ee.Cause != nil:
			return fmt.Errorf("stopped: %w", ee.Cause)
		case ee.Result.ExitCode >= 0:
			return fmt.Errorf("exit status %d", ee.Result.ExitCode)
		}
		return errors.New("killed by a signal")
	}
	return err
}

func serveKindValid(k ServeKind) bool {
	return k == ServeAudit || k == ServeVisual || k == ServeDemo
}

// serveFreePort asks the system for a loopback port nothing is listening
// on. The port is free when this returns, not held: the serve command binds
// it a moment later.
func serveFreePort() (int, error) {
	l, err := net.Listen("tcp", net.JoinHostPort(serveHost, "0"))
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		return 0, fmt.Errorf("unexpected listener address %s", l.Addr())
	}
	return addr.Port, nil
}

// serveNewID mints an SC_UX_ID: the kind, an underscore and ten random hex
// digits, so it is safe as part of a database name or a directory name and
// two copies never share one.
func serveNewID(kind ServeKind) string {
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is effectively impossible; the clock keeps
		// ids distinct within a process all the same.
		n := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(n >> (8 * i))
		}
	}
	return string(kind) + "_" + hex.EncodeToString(b[:])
}
