package worker

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newStub returns a worker that runs the shell stub instead of node, so the
// supervisor's protocol, failure handling and timeouts can be tested without
// the Desert Ant packages.
func newStub(t *testing.T, timeout time.Duration) *Worker {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("testdata", "stub-worker.sh"))
	if err != nil {
		t.Fatalf("resolve stub path: %v", err)
	}
	worker := New(Options{
		NodePath:     "/bin/sh",
		ScriptPath:   script,
		Dir:          t.TempDir(),
		ModelDir:     t.TempDir(),
		Engines:      []string{"align"},
		ReadyTimeout: 5 * time.Second,
		Log:          slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err := worker.Start(context.Background()); err != nil {
		t.Fatalf("start stub worker: %v", err)
	}
	t.Cleanup(worker.Stop)
	return worker
}

// testWriter sends the worker's stderr to the test log, so a failing test
// shows what the worker said.
type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func TestStartAndPing(t *testing.T) {
	worker := newStub(t, time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	status, err := worker.Ping(ctx)
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	if status.Node != "v99.0.0-stub" {
		t.Errorf("node = %q, want the stub's version", status.Node)
	}
	if !status.Engines["align"].Enabled {
		t.Error("align should be reported as enabled")
	}
	if worker.LastStatus() == nil {
		t.Error("the last status should be remembered for the status page")
	}
}

func TestTranscribeReturnsWords(t *testing.T) {
	worker := newStub(t, time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := worker.Transcribe(ctx, "/tmp/chunk.wav", "en")
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if result.Text != "And so my" {
		t.Errorf("text = %q", result.Text)
	}
	if len(result.Words) != 3 || result.Words[0].Text != "And" {
		t.Errorf("words = %+v", result.Words)
	}
	if result.RealtimeFactor != 12.2 {
		t.Errorf("realtime factor = %v", result.RealtimeFactor)
	}
}

func TestRefineReportsCorrections(t *testing.T) {
	worker := newStub(t, time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := worker.Refine(ctx, "/tmp/chunk.wav", "en", []Word{{Text: "And", Start: 0.24, End: 0.52}})
	if err != nil {
		t.Fatalf("refine: %v", err)
	}
	if !result.Refined || result.Corrected != 3 {
		t.Errorf("refine result = %+v", result)
	}
	if result.Words[0].Start != 0.34 {
		t.Errorf("first refined start = %v, want 0.34", result.Words[0].Start)
	}
}

func TestWarmReportsEngines(t *testing.T) {
	worker := newStub(t, time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := worker.Warm(ctx, []string{"align"})
	if err != nil {
		t.Fatalf("warm: %v", err)
	}
	if !result.Engines["align"].OK {
		t.Errorf("warm result = %+v", result.Engines)
	}
}

// TestStructuredFailure proves a worker error surfaces with its kind, so the
// HTTP layer can answer with something better than a generic 502.
func TestStructuredFailure(t *testing.T) {
	worker := newStub(t, time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := worker.Transcribe(ctx, "/tmp/fail.wav", "en")
	if err == nil {
		t.Fatal("expected an error from the stub")
	}
	var structured *Error
	if !errors.As(err, &structured) {
		t.Fatalf("error %v is not a worker error", err)
	}
	if structured.Kind != "bad_audio" {
		t.Errorf("kind = %q, want bad_audio", structured.Kind)
	}
	if !worker.Healthy() {
		t.Error("a worker error reply came from a live worker, so it must stay healthy")
	}
}

// TestTimeoutKillsTheWorker proves a request that outlives its deadline stops
// the process rather than blocking the caller for the request timeout.
func TestTimeoutKillsTheWorker(t *testing.T) {
	worker := newStub(t, time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	_, err := worker.Transcribe(ctx, "/tmp/slow.wav", "en")
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("error = %v, want ErrTimeout", err)
	}
	worker.mu.Lock()
	stopped := worker.stopped
	worker.mu.Unlock()
	if !stopped {
		t.Error("the worker should be stopped after a timeout")
	}

	// The next call starts a fresh worker instead of failing forever.
	recovered, cancelRecover := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRecover()
	if _, err := worker.Ping(recovered); err != nil {
		t.Fatalf("ping after a timeout: %v", err)
	}
}

// TestMissingNodeFailsStart proves a host without node reports the problem
// instead of hanging.
func TestMissingNodeFailsStart(t *testing.T) {
	worker := New(Options{
		NodePath:     "/nonexistent/node",
		ScriptPath:   "/nonexistent/worker.mjs",
		Dir:          t.TempDir(),
		ModelDir:     t.TempDir(),
		ReadyTimeout: time.Second,
	})
	err := worker.Start(context.Background())
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable", err)
	}
	if worker.LastError() == "" {
		t.Error("the failure should be recorded for the status page")
	}
}

// TestPoolReusesWorkers proves the pool starts its workers up front and hands
// them back afterwards.
func TestPoolReusesWorkers(t *testing.T) {
	script, err := filepath.Abs(filepath.Join("testdata", "stub-worker.sh"))
	if err != nil {
		t.Fatalf("resolve stub path: %v", err)
	}
	pool := NewPool(Options{
		NodePath:     "/bin/sh",
		ScriptPath:   script,
		Dir:          t.TempDir(),
		ModelDir:     t.TempDir(),
		ReadyTimeout: 5 * time.Second,
	}, 2)
	t.Cleanup(pool.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("start pool: %v", err)
	}
	for i := 0; i < 4; i++ {
		result, err := pool.Transcribe(ctx, "/tmp/chunk.wav", "")
		if err != nil {
			t.Fatalf("transcribe %d: %v", i, err)
		}
		if len(result.Words) != 3 {
			t.Fatalf("transcribe %d returned %d words", i, len(result.Words))
		}
	}
	if alive := pool.Alive(); alive != 2 {
		t.Errorf("alive = %d, want the two started workers", alive)
	}
	if pool.Size() != 2 {
		t.Errorf("size = %d", pool.Size())
	}
}

func TestParseNodeMajor(t *testing.T) {
	for _, testCase := range []struct {
		version string
		want    int
		wantOK  bool
	}{
		{"v24.1.0", 24, true},
		{"20.11.1", 20, true},
		{"nonsense", 0, false},
	} {
		got, err := ParseNodeMajor(testCase.version)
		if testCase.wantOK && err != nil {
			t.Errorf("ParseNodeMajor(%q) returned %v", testCase.version, err)
			continue
		}
		if testCase.wantOK && got != testCase.want {
			t.Errorf("ParseNodeMajor(%q) = %d, want %d", testCase.version, got, testCase.want)
		}
		if !testCase.wantOK && err == nil {
			t.Errorf("ParseNodeMajor(%q) should have failed", testCase.version)
		}
	}
}
