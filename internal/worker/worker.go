// Package worker supervises the Node worker that runs the on-device models.
//
// The plugin owns the worker as a child process and speaks newline-delimited
// JSON to it over stdin/stdout. Requests are serialized per worker, so a
// stalled request cannot wedge a second one; a worker that errors, times out,
// or dies is discarded and replaced.
package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Sentinel errors callers branch on.
var (
	// ErrUnavailable reports that the worker could not be started or died.
	ErrUnavailable = errors.New("worker unavailable")
	// ErrTimeout reports that a request outlived its deadline.
	ErrTimeout = errors.New("worker request timed out")
)

// Options configures the worker process.
type Options struct {
	// NodePath is the node executable.
	NodePath string
	// ScriptPath is worker.mjs.
	ScriptPath string
	// Dir is the process working directory.
	Dir string
	// ModelDir is passed as --model-dir and exported as XDG_CACHE_HOME, so
	// every model the worker downloads lands under the plugin's data dir.
	ModelDir string
	// Engines are the worker engines this deployment needs.
	Engines []string
	// AppID and LicenseEndpoint are handed to the Desert Ant SDKs.
	AppID           string
	LicenseEndpoint string
	// NodeOptions are extra node flags, such as --max-old-space-size=3072.
	NodeOptions []string
	// Log receives the worker's stderr lines and lifecycle messages.
	Log *slog.Logger
	// ReadyTimeout bounds startup.
	ReadyTimeout time.Duration
}

func (o Options) log() *slog.Logger {
	if o.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return o.Log
}

func (o Options) readyTimeout() time.Duration {
	if o.ReadyTimeout <= 0 {
		return 60 * time.Second
	}
	return o.ReadyTimeout
}

// Status is what the worker reports about itself.
type Status struct {
	Node           string                  `json:"node"`
	Platform       string                  `json:"platform"`
	ModelDir       string                  `json:"modelDir"`
	AlignDir       string                  `json:"alignDir"`
	EnabledEngines []string                `json:"enabledEngines"`
	Engines        map[string]EngineStatus `json:"engines"`
}

// EngineStatus is one engine's state inside the worker.
type EngineStatus struct {
	Enabled bool   `json:"enabled"`
	Loaded  bool   `json:"loaded"`
	Error   string `json:"error"`
}

// WarmEngineInfo is one engine's outcome from a warm request.
type WarmEngineInfo struct {
	OK              bool    `json:"ok"`
	SDKVersion      string  `json:"sdkVersion"`
	LoadedInSeconds float64 `json:"loadedInSeconds"`
	Downloaded      bool    `json:"downloaded"`
	Kind            string  `json:"kind"`
	Error           string  `json:"error"`
}

// WarmResult is the reply to a warm request.
type WarmResult struct {
	Engines map[string]WarmEngineInfo `json:"engines"`
}

// Word is one word with its timing, as both engines speak it.
type Word struct {
	Text  string  `json:"text"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// RefinedWord is a word Align returned, with its per-word verdict.
type RefinedWord struct {
	Text       string  `json:"text"`
	Start      float64 `json:"start"`
	End        float64 `json:"end"`
	Confidence float64 `json:"confidence,omitempty"`
	Refined    bool    `json:"refined"`
}

// TranscribeResult is the reply to a transcribe request.
type TranscribeResult struct {
	Engine          string  `json:"engine"`
	Text            string  `json:"text"`
	Language        string  `json:"language"`
	DurationSeconds float64 `json:"durationSeconds"`
	EngineSeconds   float64 `json:"engineSeconds"`
	RealtimeFactor  float64 `json:"realtimeFactor"`
	Words           []Word  `json:"words"`
}

// RefineResult is the reply to a refine request.
type RefineResult struct {
	Engine       string        `json:"engine"`
	Refined      bool          `json:"refined"`
	Language     string        `json:"language"`
	Skipped      string        `json:"skipped"`
	Corrected    int           `json:"corrected"`
	AlignSeconds float64       `json:"alignSeconds"`
	Words        []RefinedWord `json:"words"`
}

// Error carries the worker's structured failure.
type Error struct {
	Kind    string
	Message string
}

func (e *Error) Error() string {
	if e.Kind == "" {
		return e.Message
	}
	return e.Kind + ": " + e.Message
}

type response struct {
	ID     *int64          `json:"id"`
	OK     bool            `json:"ok"`
	Error  string          `json:"error"`
	Kind   string          `json:"kind"`
	Result json.RawMessage `json:"result"`
}

// New builds a worker that starts on first use.
func New(opts Options) *Worker { return &Worker{opts: opts} }

// Worker is one Node process.
type Worker struct {
	opts Options

	mu      sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	lines   *bufio.Reader
	nextID  int64
	stopped bool

	stderrMu sync.Mutex
	stderr   []string

	lastStatus atomic.Pointer[Status]
	lastError  atomic.Pointer[string]
}

// maxStderrLines bounds the worker output quoted in a failure message.
const maxStderrLines = 12

// Start launches the worker and waits for it to answer a ping, which loads no
// model but proves the script and its imports resolve.
func (w *Worker) Start(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.startLocked(ctx)
}

func (w *Worker) startLocked(ctx context.Context) error {
	if w.cmd != nil && !w.stopped {
		return nil
	}
	args := append([]string(nil), w.opts.NodeOptions...)
	args = append(args, w.opts.ScriptPath, "--model-dir", w.opts.ModelDir)
	if len(w.opts.Engines) > 0 {
		args = append(args, "--engines", strings.Join(w.opts.Engines, ","))
	}

	//nolint:gosec // node_path and the worker path are operator settings for a locally installed plugin.
	cmd := exec.Command(w.opts.NodePath, args...)
	cmd.Dir = w.opts.Dir
	cmd.Env = w.env()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return w.fail(fmt.Errorf("%w: open worker stdin: %w", ErrUnavailable, err))
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return w.fail(fmt.Errorf("%w: open worker stdout: %w", ErrUnavailable, err))
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return w.fail(fmt.Errorf("%w: open worker stderr: %w", ErrUnavailable, err))
	}
	if err := cmd.Start(); err != nil {
		return w.fail(fmt.Errorf("%w: start %s: %w", ErrUnavailable, w.opts.NodePath, err))
	}

	w.cmd = cmd
	w.stdin = stdin
	w.lines = bufio.NewReaderSize(stdout, 1<<20)
	w.stopped = false
	w.nextID = 0
	go w.copyStderr(stderr)

	pingCtx, cancel := context.WithTimeout(ctx, w.opts.readyTimeout())
	defer cancel()
	if err := w.callLocked(pingCtx, "ping", nil, nil); err != nil {
		said := strings.TrimSpace(w.LastStderr())
		w.stopLocked()
		if said != "" {
			return w.fail(fmt.Errorf("%w: worker did not answer ping: %w (worker said: %s)", ErrUnavailable, err, said))
		}
		return w.fail(fmt.Errorf("%w: worker did not answer ping: %w", ErrUnavailable, err))
	}
	return nil
}

func (w *Worker) fail(err error) error {
	message := err.Error()
	w.lastError.Store(&message)
	return err
}

func (w *Worker) env() []string {
	env := []string{}
	for _, name := range []string{"PATH", "HOME", "TMPDIR", "TZ", "LANG", "SSL_CERT_FILE", "SSL_CERT_DIR",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	env = append(env, "XDG_CACHE_HOME="+w.opts.ModelDir)
	if w.opts.AppID != "" {
		env = append(env, "DAL_APP_ID="+w.opts.AppID)
	}
	if w.opts.LicenseEndpoint != "" {
		env = append(env, "DAL_LICENSE_ENDPOINT="+w.opts.LicenseEndpoint)
	}
	return env
}

func (w *Worker) copyStderr(stderr io.Reader) {
	scanner := bufio.NewScanner(stderr)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		w.rememberStderr(line)
		w.opts.log().Debug("worker: " + line)
	}
}

// rememberStderr keeps the tail of what the worker said, so a start failure can
// quote node's own complaint instead of leaving the operator with an EOF.
func (w *Worker) rememberStderr(line string) {
	w.stderrMu.Lock()
	w.stderr = append(w.stderr, line)
	if len(w.stderr) > maxStderrLines {
		w.stderr = w.stderr[len(w.stderr)-maxStderrLines:]
	}
	w.stderrMu.Unlock()
}

// LastStderr returns the most recent lines the worker wrote to stderr.
func (w *Worker) LastStderr() string {
	w.stderrMu.Lock()
	defer w.stderrMu.Unlock()
	return strings.Join(append([]string(nil), w.stderr...), "\n")
}

// Call sends one command and decodes its result into out (which may be nil).
func (w *Worker) Call(ctx context.Context, cmd string, payload any, out any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cmd == nil || w.stopped {
		if err := w.startLocked(ctx); err != nil {
			return err
		}
	}
	return w.callLocked(ctx, cmd, payload, out)
}

func (w *Worker) callLocked(ctx context.Context, cmd string, payload any, out any) error {
	request := map[string]any{"cmd": cmd}
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("encode worker request: %w", err)
		}
		fields := map[string]any{}
		if err := json.Unmarshal(encoded, &fields); err != nil {
			return fmt.Errorf("encode worker request: %w", err)
		}
		for key, value := range fields {
			request[key] = value
		}
	}
	w.nextID++
	id := w.nextID
	request["id"] = id

	line, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("encode worker request: %w", err)
	}
	line = append(line, '\n')

	if _, err := w.stdin.Write(line); err != nil {
		w.stopLocked()
		return w.fail(fmt.Errorf("%w: write worker request: %w", ErrUnavailable, err))
	}

	reply, err := w.readLine(ctx)
	if err != nil {
		return err
	}
	if reply.ID == nil {
		return w.fail(fmt.Errorf("%w: worker replied without an id: %s", ErrUnavailable, reply.Error))
	}
	if *reply.ID != id {
		return w.fail(fmt.Errorf("%w: worker replied to request %d while %d was in flight", ErrUnavailable, *reply.ID, id))
	}
	if !reply.OK {
		return &Error{Kind: reply.Kind, Message: reply.Error}
	}
	if out != nil && len(reply.Result) > 0 {
		if err := json.Unmarshal(reply.Result, out); err != nil {
			return fmt.Errorf("decode worker result: %w", err)
		}
	}
	return nil
}

func (w *Worker) readLine(ctx context.Context) (*response, error) {
	type readResult struct {
		line string
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		line, err := w.lines.ReadString('\n')
		done <- readResult{line: line, err: err}
	}()
	select {
	case <-ctx.Done():
		// A node process deep inside a native model call cannot be
		// interrupted politely: close its pipes and let the kill land.
		w.stopLocked()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, w.fail(fmt.Errorf("%w: %w", ErrTimeout, ctx.Err()))
		}
		return nil, w.fail(fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err()))
	case result := <-done:
		if result.err != nil {
			w.stopLocked()
			return nil, w.fail(fmt.Errorf("%w: read worker reply: %w", ErrUnavailable, result.err))
		}
		trimmed := strings.TrimSpace(result.line)
		if trimmed == "" {
			return nil, w.fail(fmt.Errorf("%w: worker wrote an empty line to stdout", ErrUnavailable))
		}
		var reply response
		if err := json.Unmarshal([]byte(trimmed), &reply); err != nil {
			return nil, w.fail(fmt.Errorf("%w: worker wrote a non-JSON line to stdout: %q", ErrUnavailable, trimmed))
		}
		return &reply, nil
	}
}

// Ping returns the worker's self-description, starting it if needed.
func (w *Worker) Ping(ctx context.Context) (*Status, error) {
	var status Status
	if err := w.Call(ctx, "ping", nil, &status); err != nil {
		return nil, err
	}
	w.lastStatus.Store(&status)
	return &status, nil
}

// LastStatus returns the most recent successful ping result, if any.
func (w *Worker) LastStatus() *Status { return w.lastStatus.Load() }

// LastError returns why the worker last failed, if it did.
func (w *Worker) LastError() string {
	if message := w.lastError.Load(); message != nil {
		return *message
	}
	return ""
}

// Warm loads the requested engines, downloading their weights if needed.
func (w *Worker) Warm(ctx context.Context, engines []string) (*WarmResult, error) {
	result := WarmResult{}
	if err := w.Call(ctx, "warm", map[string]any{"engines": engines}, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Transcribe runs the on-device recognizer over one audio file.
func (w *Worker) Transcribe(ctx context.Context, audioPath, language string) (*TranscribeResult, error) {
	payload := map[string]any{"audio": audioPath}
	if language != "" {
		payload["language"] = language
	}
	result := TranscribeResult{}
	if err := w.Call(ctx, "transcribe", payload, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Refine hands the recognizer's words back to Align for tighter timings.
func (w *Worker) Refine(ctx context.Context, audioPath, language string, words []Word) (*RefineResult, error) {
	payload := map[string]any{"audio": audioPath, "words": words}
	if language != "" {
		payload["language"] = language
	}
	result := RefineResult{}
	if err := w.Call(ctx, "refine", payload, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Stop shuts the worker down, politely first and by force afterwards.
func (w *Worker) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopLocked()
}

func (w *Worker) stopLocked() {
	if w.cmd == nil || w.stopped {
		return
	}
	w.stopped = true
	stdin := w.stdin
	cmd := w.cmd
	w.cmd = nil
	w.stdin = nil

	if stdin != nil {
		_, _ = io.WriteString(stdin, "{\"cmd\":\"shutdown\"}\n")
		_ = stdin.Close()
	}
	if cmd.Process != nil {
		go func() {
			time.Sleep(3 * time.Second)
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
			}
		}()
	}
	go func() { _ = cmd.Wait() }()
}

// Healthy reports whether the worker has a live process.
func (w *Worker) Healthy() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cmd != nil && !w.stopped
}

// Pool keeps a small set of workers and reuses them across requests.
type Pool struct {
	opts Options

	idle    chan *Worker
	size    int
	started atomic.Int64

	mu  sync.Mutex
	all []*Worker
}

// NewPool builds a pool of size workers (at least 1).
func NewPool(opts Options, size int) *Pool {
	if size < 1 {
		size = 1
	}
	return &Pool{opts: opts, size: size, idle: make(chan *Worker, size)}
}

// Size is the configured worker count.
func (p *Pool) Size() int { return p.size }

// Alive reports how many workers are currently running.
func (p *Pool) Alive() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	alive := 0
	for _, worker := range p.all {
		if worker.Healthy() {
			alive++
		}
	}
	return alive
}

// Start brings the configured workers up and leaves them idle, ready for the
// first request. A failure is not fatal: requests start a replacement on
// demand, and the status page reports the last error.
func (p *Pool) Start(ctx context.Context) error {
	var firstErr error
	for i := 0; i < p.size; i++ {
		worker, err := p.spawn(ctx)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		p.idle <- worker
	}
	return firstErr
}

// Status pings one worker and reports what it finds.
func (p *Pool) Status(ctx context.Context) (*Status, error) {
	worker, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer p.release(worker)
	return worker.Ping(ctx)
}

// Warm loads the given engines on one worker.
func (p *Pool) Warm(ctx context.Context, engines []string) (*WarmResult, error) {
	worker, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer p.release(worker)
	return worker.Warm(ctx, engines)
}

// Transcribe runs one transcription on an available worker.
func (p *Pool) Transcribe(ctx context.Context, audioPath, language string) (*TranscribeResult, error) {
	worker, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer p.release(worker)
	return worker.Transcribe(ctx, audioPath, language)
}

// Refine runs one refinement on an available worker.
func (p *Pool) Refine(ctx context.Context, audioPath, language string, words []Word) (*RefineResult, error) {
	worker, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer p.release(worker)
	return worker.Refine(ctx, audioPath, language, words)
}

// LastError reports the most recent worker failure, for the status page.
func (p *Pool) LastError() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	latest := ""
	for _, worker := range p.all {
		if message := worker.LastError(); message != "" {
			latest = message
		}
	}
	return latest
}

func (p *Pool) acquire(ctx context.Context) (*Worker, error) {
	select {
	case worker := <-p.idle:
		return worker, nil
	default:
	}
	if p.started.Load() < int64(p.size) {
		return p.spawn(ctx)
	}
	select {
	case worker := <-p.idle:
		return worker, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: waiting for a free worker: %w", ErrUnavailable, ctx.Err())
	}
}

func (p *Pool) spawn(ctx context.Context) (*Worker, error) {
	worker := &Worker{opts: p.opts}
	if err := worker.Start(ctx); err != nil {
		return nil, err
	}
	p.started.Add(1)
	p.mu.Lock()
	p.all = append(p.all, worker)
	p.mu.Unlock()
	return worker, nil
}

// release returns a healthy worker to the pool and discards an unhealthy one.
func (p *Pool) release(worker *Worker) {
	if worker == nil {
		return
	}
	if !worker.Healthy() {
		p.forget(worker)
		return
	}
	select {
	case p.idle <- worker:
	default:
		p.forget(worker)
	}
}

func (p *Pool) forget(worker *Worker) {
	p.started.Add(-1)
	worker.Stop()
	p.mu.Lock()
	for i, existing := range p.all {
		if existing == worker {
			p.all = append(p.all[:i], p.all[i+1:]...)
			break
		}
	}
	p.mu.Unlock()
}

// Close stops every worker.
func (p *Pool) Close() {
	p.mu.Lock()
	workers := append([]*Worker(nil), p.all...)
	p.all = nil
	p.mu.Unlock()
	for _, worker := range workers {
		worker.Stop()
	}
}

// Describe renders the pool for a log line.
func (p *Pool) Describe() string {
	return fmt.Sprintf("workers=%d alive=%d script=%s", p.size, p.Alive(), filepath.Base(p.opts.ScriptPath))
}

// ParseNodeMajor returns the major version of a node binary, e.g. 24 from
// "v24.1.0".
func ParseNodeMajor(version string) (int, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(version), "v")
	parts := strings.SplitN(trimmed, ".", 2)
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, fmt.Errorf("parse node version %q: %w", version, err)
	}
	return major, nil
}
