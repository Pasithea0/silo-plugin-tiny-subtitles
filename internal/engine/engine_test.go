package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/config"
)

func testSettings(t *testing.T) config.Settings {
	t.Helper()
	settings := config.Defaults()
	settings.DataDir = t.TempDir()
	settings.ModelDir = filepath.Join(settings.DataDir, "models")
	settings.NodePath = "node"
	settings.NpmPath = "npm"
	return settings
}

func TestPackagesFollowTheEngine(t *testing.T) {
	voz := testSettings(t)
	voz.Engine = config.EngineVoz
	packages := Packages(voz)
	if len(packages) != 3 {
		t.Fatalf("voz packages = %v, want align, voz and onnxruntime-node", packages)
	}
	if packages[VozPackage] != VozVersion || packages[ORTPackage] != ORTVersion || packages[AlignPackage] != AlignVersion {
		t.Errorf("versions = %v", packages)
	}

	endpoint := testSettings(t)
	endpoint.Engine = config.EngineEndpoint
	packages = Packages(endpoint)
	if len(packages) != 1 || packages[AlignPackage] == "" {
		t.Errorf("endpoint packages = %v, want only align", packages)
	}
}

// TestStageWorkerWritesAPackageForTheEngine proves the staged package.json
// pins the versions this release was tested against, and that an endpoint
// deployment does not pull the 337 MB recognizer.
func TestStageWorkerWritesAPackageForTheEngine(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "worker.mjs"), []byte("// worker\n"), 0o644); err != nil {
		t.Fatalf("write source worker: %v", err)
	}

	settings := testSettings(t)
	settings.Engine = config.EngineEndpoint
	if err := StageWorkerFrom(settings, source); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if data, err := os.ReadFile(settings.ScriptPath()); err != nil || string(data) != "// worker\n" {
		t.Fatalf("staged worker = %q (%v)", data, err)
	}
	manifest := readPackageJSON(t, settings.WorkerDir())
	dependencies, _ := manifest["dependencies"].(map[string]any)
	if len(dependencies) != 1 || dependencies[AlignPackage] != AlignVersion {
		t.Errorf("dependencies = %v, want only align", dependencies)
	}

	settings.Engine = config.EngineVoz
	if err := StageWorkerFrom(settings, source); err != nil {
		t.Fatalf("stage for voz: %v", err)
	}
	manifest = readPackageJSON(t, settings.WorkerDir())
	dependencies, _ = manifest["dependencies"].(map[string]any)
	if len(dependencies) != 3 {
		t.Errorf("dependencies = %v, want all three packages", dependencies)
	}
	if engines, _ := manifest["engines"].(map[string]any); engines["node"] != ">=20" {
		t.Errorf("engines = %v, want a node floor", manifest["engines"])
	}
	if _, err := os.Stat(settings.TempDir()); err != nil {
		t.Errorf("staging should create the temp directory: %v", err)
	}
}

// TestDependenciesInstalledTracksEngineAndVersions proves a stale install is
// re-done instead of silently reused.
func TestDependenciesInstalledTracksEngineAndVersions(t *testing.T) {
	settings := testSettings(t)
	settings.Engine = config.EngineVoz
	if err := os.MkdirAll(settings.WorkerDir(), 0o755); err != nil {
		t.Fatalf("create worker dir: %v", err)
	}
	for _, name := range []string{AlignPackage, VozPackage, ORTPackage} {
		if err := os.MkdirAll(filepath.Join(settings.WorkerDir(), "node_modules", name), 0o755); err != nil {
			t.Fatalf("create node_modules: %v", err)
		}
	}

	if DependenciesInstalled(settings) {
		t.Error("nothing is installed until the marker says so")
	}
	if err := writeDeps(settings, Deps{
		Engine:      config.EngineVoz,
		Packages:    Packages(settings),
		InstalledAt: time.Now(),
	}); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	if !DependenciesInstalled(settings) {
		t.Error("the packages and marker are in place, so the install counts")
	}

	// A different engine, or a version bump, invalidates it.
	settings.Engine = config.EngineEndpoint
	if DependenciesInstalled(settings) {
		t.Error("a different engine must invalidate the install")
	}
	settings.Engine = config.EngineVoz
	if err := writeDeps(settings, Deps{
		Engine:   config.EngineVoz,
		Packages: map[string]string{AlignPackage: "0.0.1"},
	}); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	if DependenciesInstalled(settings) {
		t.Error("a pinned-version change must invalidate the install")
	}

	// A missing directory on disk invalidates it too.
	if err := writeDeps(settings, Deps{Engine: config.EngineVoz, Packages: Packages(settings)}); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(settings.WorkerDir(), "node_modules", VozPackage)); err != nil {
		t.Fatalf("remove package: %v", err)
	}
	if DependenciesInstalled(settings) {
		t.Error("a package directory that is gone must invalidate the install")
	}
}

func TestNodeSatisfies(t *testing.T) {
	cases := map[string]bool{
		"v24.1.0":  true,
		"20.11.1":  true,
		"18.19.0":  false,
		"":         false,
		"nonsense": false,
	}
	for version, want := range cases {
		if got := NodeSatisfies(version); got != want {
			t.Errorf("NodeSatisfies(%q) = %v, want %v", version, got, want)
		}
	}
}

func TestNodeVersionReportsAMissingBinary(t *testing.T) {
	if _, err := NodeVersion(context.Background(), "/nonexistent/node"); err == nil {
		t.Fatal("expected an error for a missing node")
	} else if !strings.Contains(err.Error(), "node is not available") {
		t.Errorf("error = %v, want it to name the missing node", err)
	}
}

// TestInstallDependenciesNeedsNode keeps a host without node from being told
// the install succeeded.
func TestInstallDependenciesNeedsNode(t *testing.T) {
	settings := testSettings(t)
	settings.NodePath = "/nonexistent/node"
	settings.NpmPath = "/nonexistent/npm"
	if _, err := InstallDependencies(context.Background(), settings); err == nil {
		t.Fatal("expected an error")
	}
}

func readPackageJSON(t *testing.T, dir string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		t.Fatalf("read package.json: %v", err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("decode package.json: %v", err)
	}
	return manifest
}
