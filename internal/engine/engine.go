// Package engine prepares the Node worker on disk: it stages the packaged
// worker sources into the plugin's data directory and installs the Desert Ant
// packages the configured engine needs.
//
// The packages are installed with the host's own npm rather than vendored
// into the plugin package: onnxruntime-node alone is several hundred megabytes
// unpacked, which no one wants to re-download on every plugin update. The
// pinned versions here are the ones this release was tested against.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/config"
)

// Pinned worker dependency versions. The worker's own package.json carries the
// same pins for development; TestDependencyVersionsMatchWorkerPackage keeps
// the two in step.
const (
	AlignPackage = "@desert-ant-labs/align"
	VozPackage   = "@desert-ant-labs/voz"
	ORTPackage   = "onnxruntime-node"

	AlignVersion = "4.2.3"
	VozVersion   = "4.2.3"
	ORTVersion   = "1.31.1"

	// MinNodeMajor is the oldest node the worker runs on.
	MinNodeMajor = 20
)

// DepsFile records what was installed, so an engine change or a version bump
// reinstalls instead of silently running with the wrong packages.
const DepsFile = ".deps.json"

// ErrNodeMissing marks a host without the node runtime the worker needs.
var ErrNodeMissing = errors.New("node is not available")

// Deps describes one installed dependency set.
type Deps struct {
	Engine      string            `json:"engine"`
	Packages    map[string]string `json:"packages"`
	InstalledAt time.Time         `json:"installedAt"`
	NodeVersion string            `json:"nodeVersion"`
	NpmVersion  string            `json:"npmVersion"`
}

// Packages returns the dependency set for an engine: Align is always needed,
// Voz only when it does the recognizing.
func Packages(settings config.Settings) map[string]string {
	packages := map[string]string{AlignPackage: AlignVersion}
	if settings.Engine == config.EngineVoz {
		packages[VozPackage] = VozVersion
		packages[ORTPackage] = ORTVersion
	}
	return packages
}

// NodeVersion reads the node version, or reports ErrNodeMissing.
func NodeVersion(ctx context.Context, nodePath string) (string, error) {
	output, err := run(ctx, nodePath, "--version")
	if err != nil {
		return "", fmt.Errorf("%w: %s: %v", ErrNodeMissing, nodePath, err)
	}
	return strings.TrimSpace(output), nil
}

// NpmVersion reads the npm version, or reports ErrNodeMissing.
func NpmVersion(ctx context.Context, npmPath string) (string, error) {
	output, err := run(ctx, npmPath, "--version")
	if err != nil {
		return "", fmt.Errorf("%w: %s: %v", ErrNodeMissing, npmPath, err)
	}
	return strings.TrimSpace(output), nil
}

// NodeSatisfies reports whether a node version string meets MinNodeMajor.
func NodeSatisfies(version string) bool {
	trimmed := strings.TrimPrefix(strings.TrimSpace(version), "v")
	parts := strings.SplitN(trimmed, ".", 2)
	if len(parts) == 0 {
		return false
	}
	major := 0
	if _, err := fmt.Sscanf(parts[0], "%d", &major); err != nil {
		return false
	}
	return major >= MinNodeMajor
}

// StageWorker copies the packaged worker sources into the data directory and
// writes the package.json for the configured engine.
func StageWorker(settings config.Settings) error {
	source, err := config.PackagedWorkerDir()
	if err != nil {
		return err
	}
	return StageWorkerFrom(settings, source)
}

// StageWorkerFrom stages the worker from an explicit source directory, which
// is what tests use instead of the plugin's own installation directory.
func StageWorkerFrom(settings config.Settings, source string) error {
	if _, err := os.Stat(filepath.Join(source, "worker.mjs")); err != nil {
		return fmt.Errorf("the plugin package has no worker at %q: %w", source, err)
	}
	if err := os.MkdirAll(settings.WorkerDir(), 0o755); err != nil {
		return fmt.Errorf("create worker directory: %w", err)
	}
	if err := copyFile(filepath.Join(source, "worker.mjs"), settings.ScriptPath()); err != nil {
		return err
	}
	manifest, err := workerPackageJSON(settings)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(settings.WorkerDir(), "package.json"), manifest, 0o644); err != nil {
		return fmt.Errorf("write worker package.json: %w", err)
	}
	// npm needs a place to put its own state inside a read-only install dir.
	if err := os.MkdirAll(settings.TempDir(), 0o755); err != nil {
		return fmt.Errorf("create temp directory: %w", err)
	}
	return nil
}

// DependenciesInstalled reports whether the worker's node_modules match the
// configured engine and pinned versions.
func DependenciesInstalled(settings config.Settings) bool {
	installed, err := readDeps(settings)
	if err != nil {
		return false
	}
	if installed.Engine != settings.Engine {
		return false
	}
	wanted := Packages(settings)
	if len(installed.Packages) != len(wanted) {
		return false
	}
	for name, version := range wanted {
		if installed.Packages[name] != version {
			return false
		}
	}
	for name := range wanted {
		if _, err := os.Stat(filepath.Join(settings.WorkerDir(), "node_modules", name)); err != nil {
			return false
		}
	}
	return true
}

// InstallDependencies runs npm install in the worker directory and records the
// result. It returns the tail of npm's output for the operator to read.
func InstallDependencies(ctx context.Context, settings config.Settings) (string, error) {
	if err := StageWorker(settings); err != nil {
		return "", err
	}
	nodeVersion, nodeErr := NodeVersion(ctx, settings.NodePath)
	if nodeErr != nil {
		return "", nodeErr
	}
	npmVersion, npmErr := NpmVersion(ctx, settings.NpmPath)
	if npmErr != nil {
		return "", fmt.Errorf("npm is not available at %q (it ships with node): %w", settings.NpmPath, npmErr)
	}

	logPath := filepath.Join(settings.WorkerDir(), "npm-install.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return "", fmt.Errorf("create npm log: %w", err)
	}
	defer func() { _ = logFile.Close() }()

	args := []string{"install", "--no-audit", "--no-fund", "--omit=dev", "--loglevel=error"}
	//nolint:gosec // the operator configures npm_path; the arguments are fixed.
	cmd := exec.CommandContext(ctx, settings.NpmPath, args...)
	cmd.Dir = settings.WorkerDir()
	cmd.Env = append(os.Environ(), "npm_config_update_notifier=false")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	runErr := cmd.Run()

	tail := tailOfFile(logPath, 4000)
	if runErr != nil {
		return tail, fmt.Errorf("npm install failed: %w (see %s)", runErr, logPath)
	}
	record := Deps{
		Engine:      settings.Engine,
		Packages:    Packages(settings),
		InstalledAt: time.Now().UTC(),
		NodeVersion: nodeVersion,
		NpmVersion:  npmVersion,
	}
	if err := writeDeps(settings, record); err != nil {
		return tail, err
	}
	return tail, nil
}

// Installed returns what the last install recorded, if anything.
func Installed(settings config.Settings) (*Deps, error) {
	return readDeps(settings)
}

// ReadyProbe runs the worker's own ping through node, without starting the
// long-lived worker, to prove the packages resolve. Used by Warm.
func ReadyProbe(ctx context.Context, settings config.Settings) (string, error) {
	script := "import('" + AlignPackage + "/native').then(() => console.log('align ok'))"
	output, err := runIn(ctx, settings.NodePath, settings.WorkerDir(), []string{"--input-type=module", "-e", script})
	if err != nil {
		return "", fmt.Errorf("the worker's packages do not load: %v: %s", err, strings.TrimSpace(output))
	}
	return strings.TrimSpace(output), nil
}

func workerPackageJSON(settings config.Settings) ([]byte, error) {
	packages := Packages(settings)
	dependencies := map[string]string{}
	for name, version := range packages {
		dependencies[name] = version
	}
	manifest := map[string]any{
		"name":         "silo-plugin-tiny-subtitles-worker",
		"private":      true,
		"version":      "0.1.0",
		"description":  "Node worker that runs Desert Ant Align and Voz for the Silo Tiny Subtitles plugin.",
		"type":         "module",
		"license":      "Apache-2.0",
		"engines":      map[string]string{"node": fmt.Sprintf(">=%d", MinNodeMajor)},
		"dependencies": dependencies,
	}
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode worker package.json: %w", err)
	}
	return append(encoded, '\n'), nil
}

func readDeps(settings config.Settings) (*Deps, error) {
	data, err := os.ReadFile(filepath.Join(settings.WorkerDir(), DepsFile))
	if err != nil {
		return nil, err
	}
	record := Deps{}
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("decode %s: %w", DepsFile, err)
	}
	return &record, nil
}

func writeDeps(settings config.Settings, record Deps) error {
	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", DepsFile, err)
	}
	if err := os.WriteFile(filepath.Join(settings.WorkerDir(), DepsFile), append(encoded, '\n'), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", DepsFile, err)
	}
	return nil
}

func copyFile(from, to string) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return fmt.Errorf("read %q: %w", from, err)
	}
	if err := os.WriteFile(to, data, 0o644); err != nil {
		return fmt.Errorf("write %q: %w", to, err)
	}
	return nil
}

func run(ctx context.Context, binary string, args ...string) (string, error) {
	return runIn(ctx, binary, "", args)
}

func runIn(ctx context.Context, binary, dir string, args []string) (string, error) {
	//nolint:gosec // the binary is an operator setting for a locally installed plugin.
	cmd := exec.CommandContext(ctx, binary, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = os.Environ()
	output, err := cmd.CombinedOutput()
	text := string(output)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			return text, ErrNodeMissing
		}
		return text, fmt.Errorf("%s %s: %w: %s", binary, strings.Join(args, " "), err, strings.TrimSpace(text))
	}
	return text, nil
}

func tailOfFile(path string, limit int64) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return ""
	}
	offset := int64(0)
	if info.Size() > limit {
		offset = info.Size() - limit
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return ""
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
