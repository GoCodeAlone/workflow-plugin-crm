package releaseworkflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Native integration is opt-in and requires the externally checksum-qualified
// Linux v2.20.3 binary. No tool downloads, release commands or network fixtures.
var hookConfig = flag.String("hook-config", "../../.goreleaser.yaml", "actual configuration under test")
var hookEngine = flag.String("hook-engine", "", "qualified GoReleaser v2.20.3 Linux amd64 binary")
var hookBaseline = flag.String("hook-baseline", "", "unchanged pre-fix GoReleaser configuration")

const hookEngineSHA = "d124b61b79baf6d7e2727bb018e7115c045c076df82c13795bb19f9ace4b612d"
const fixtureVersion = "0.1.5-hook"

func hookRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Accept only the repository's simple scalar list, failing on structural drift.
// JSON decoding preserves the double-quoted YAML scalar's escapes. Commands
// are never split or evaluated here: the native engine owns that operation.
func configuredHooks(t *testing.T, path string) []string {
	t.Helper()
	lines := strings.Split(string(hookRead(t, path)), "\n")
	start := -1
	for i, line := range lines {
		if line == "before:" {
			if start >= 0 {
				t.Fatal("duplicate before section")
			}
			start = i
		}
	}
	if start < 0 || start+1 >= len(lines) || lines[start+1] != "  hooks:" {
		t.Fatal("unsupported before section")
	}
	var hooks []string
	for _, line := range lines[start+2:] {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			break
		}
		if !strings.HasPrefix(line, "    - ") {
			t.Fatal("unsupported hook syntax")
		}
		scalar := strings.TrimPrefix(line, "    - ")
		if strings.HasPrefix(scalar, "\"") {
			var command string
			if err := json.Unmarshal([]byte(scalar), &command); err != nil {
				t.Fatal(err)
			}
			hooks = append(hooks, command)
		} else if scalar == "go mod tidy" || scalar == "rm -f plugin.json.bak" {
			hooks = append(hooks, scalar)
		} else {
			t.Fatalf("unsupported plain hook %q", scalar)
		}
	}
	if len(hooks) == 0 {
		t.Fatal("empty hooks")
	}
	return hooks
}

func TestBeforeHookLayout(t *testing.T) {
	hooks := configuredHooks(t, *hookConfig)
	if len(hooks) != 3 || hooks[0] != "go mod tidy" || hooks[2] != "rm -f plugin.json.bak" {
		t.Fatalf("expected tidy, rewrite, separate cleanup: %q", hooks)
	}
	if !strings.HasPrefix(hooks[1], "sed -i.bak -e ") || !strings.HasSuffix(hooks[1], " plugin.json") || strings.Contains(hooks[1], "&&") {
		t.Fatalf("unexpected manifest rewrite hook: %q", hooks[1])
	}
}

type hookFixture struct {
	t            *testing.T
	root, engine string
	env          []string
	original     []byte
	uncertain    bool
}

func newHookFixture(t *testing.T, hooks []string) *hookFixture {
	t.Helper()
	root, err := os.MkdirTemp("", "crm-hook-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	f := &hookFixture{t: t, root: root, engine: *hookEngine, original: hookRead(t, "../../plugin.json")}
	t.Cleanup(func() {
		if f.uncertain {
			t.Logf("retaining uncertain fixture %s", f.root)
			return
		}
		if err := os.RemoveAll(f.root); err != nil {
			t.Error(err)
			return
		}
		if _, err := os.Lstat(f.root); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("fixture cleanup unverified: %v", err)
		}
	})
	// Native commands inherit only the explicitly admitted test environment.
	f.env = append(os.Environ(), "HOME="+f.root, "GO111MODULE=on", "GOPROXY=off", "GOSUMDB=sum.golang.org", "GOVCS=*:off", "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOTELEMETRY=off", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	f.write("go.mod", []byte("module example.invalid/crm-hook-fixture\n\ngo 1.27.4\n"), 0600)
	f.write("main.go", []byte("package main\nfunc main() {}\n"), 0600)
	f.write("plugin.json", f.original, 0600)
	f.write("keep.bak", []byte("unrelated backup\n"), 0600)
	cfg := map[string]any{
		"version": 2, "project_name": "crm-hook-fixture", "before": map[string]any{"hooks": hooks},
		"builds":   []any{map[string]any{"id": "hook-fixture", "skip": true}},
		"snapshot": map[string]any{"version_template": fixtureVersion}, "gomod": map[string]any{"proxy": false},
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.write("fixture.yml", b, 0600)
	for _, args := range [][]string{
		{"init", "--quiet"}, {"add", "go.mod", "main.go", "plugin.json"},
		{"-c", "user.name=Hook Fixture", "-c", "user.email=hook@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "-m", "fixture"},
		{"remote", "add", "origin", "https://github.com/GoCodeAlone/workflow-plugin-crm.git"},
	} {
		code, out := f.command("git", args...)
		if code != 0 {
			t.Fatalf("fixture git failed: %s", out)
		}
	}
	return f
}

func (f *hookFixture) write(name string, data []byte, mode os.FileMode) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, name), data, mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f *hookFixture) command(name string, args ...string) (int, string) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = f.root, f.env, time.Second
	reader, writer, err := os.Pipe()
	if err != nil {
		f.t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		writer.Close()
		reader.Close()
		f.t.Fatalf("fixture command did not start: %v", err)
	}
	writer.Close()
	var output bytes.Buffer
	drained := make(chan error, 1)
	go func() { _, err := io.Copy(&output, reader); drained <- err }()
	err = cmd.Wait()
	select {
	case drainErr := <-drained:
		reader.Close()
		if drainErr != nil {
			f.uncertain = true
			f.t.Fatalf("fixture output completion uncertain: %v", drainErr)
		}
	case <-time.After(time.Second):
		f.uncertain = true
		reader.Close()
		<-drained
		f.t.Fatal("fixture output remained open")
	}
	out := output.String()
	if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) {
		f.uncertain = true
		f.t.Fatalf("uncertain fixture command completion: %v: %s", err, out)
	}
	if err == nil {
		return 0, out
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), out
	}
	f.t.Fatalf("fixture command did not start: %v", err)
	return -1, ""
}

func (f *hookFixture) run(extra ...string) (int, string) {
	f.t.Helper()
	args := []string{"build", "--snapshot", "--config", "fixture.yml", "--parallelism", "1", "--timeout", "10s", "--clean"}
	code, out := f.command(f.engine, append(args, extra...)...)
	f.t.Logf("native hook engine exit=%d\n%s", code, out)
	if !bytes.Equal(hookRead(f.t, filepath.Join(f.root, "keep.bak")), []byte("unrelated backup\n")) {
		f.t.Fatal("unrelated file changed")
	}
	artifacts := filepath.Join(f.root, "dist", "artifacts.json")
	if b, err := os.ReadFile(artifacts); err == nil {
		var entries []map[string]any
		if err = json.Unmarshal(b, &entries); err != nil {
			f.t.Fatal(err)
		}
		for _, entry := range entries {
			if entry["type"] == "Binary" {
				f.t.Fatal("unexpected compiled binary")
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		f.t.Fatal(err)
	}
	return code, out
}

func (f *hookFixture) expectRewritten() {
	f.t.Helper()
	var expected, actual map[string]any
	if err := json.Unmarshal(f.original, &expected); err != nil {
		f.t.Fatal(err)
	}
	expected["version"] = fixtureVersion
	downloads, ok := expected["downloads"].([]any)
	if !ok || len(downloads) != 6 {
		f.t.Fatal("expected six download entries")
	}
	for _, download := range downloads {
		item := download.(map[string]any)
		url := item["url"].(string)
		if !strings.Contains(url, "/releases/download/v0.1.4/") {
			f.t.Fatal("baseline download changed")
		}
		item["url"] = strings.ReplaceAll(url, "/releases/download/v0.1.4/", "/releases/download/v"+fixtureVersion+"/")
	}
	if err := json.Unmarshal(hookRead(f.t, filepath.Join(f.root, "plugin.json")), &actual); err != nil {
		f.t.Fatal(err)
	}
	if !reflect.DeepEqual(expected, actual) {
		f.t.Fatal("rewritten manifest differs from intended version/URL-only change")
	}
}

func (f *hookFixture) backup(want bool) {
	f.t.Helper()
	_, err := os.Stat(filepath.Join(f.root, "plugin.json.bak"))
	if want && err != nil {
		f.t.Fatalf("expected backup: %v", err)
	}
	if !want && !errors.Is(err, os.ErrNotExist) {
		f.t.Fatalf("unexpected backup: %v", err)
	}
}

func TestBeforeHooksNative(t *testing.T) {
	if *hookEngine == "" {
		t.Skip("requires explicitly qualified GoReleaser v2.20.3; source layout test still runs")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Fatal("qualified engine is Linux amd64 only")
	}
	if !filepath.IsAbs(*hookEngine) || *hookBaseline == "" {
		t.Fatal("absolute qualified engine and baseline config required")
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(hookRead(t, *hookEngine))); got != hookEngineSHA {
		t.Fatalf("engine digest mismatch: %s", got)
	}
	hooks := configuredHooks(t, *hookConfig)
	baseline := configuredHooks(t, *hookBaseline)
	if len(baseline) != 2 || baseline[0] != "go mod tidy" || !strings.HasSuffix(baseline[1], " plugin.json && rm -f plugin.json.bak") {
		t.Fatal("unexpected baseline hooks")
	}
	for _, name := range []string{"fixed_success", "repeat", "sed_failure", "cleanup_failure", "baseline_control", "omitted_cleanup_control", "skipped_before_control"} {
		t.Run(name, func(t *testing.T) {
			selected := append([]string(nil), hooks...)
			if name == "baseline_control" {
				selected = baseline
			}
			if name == "omitted_cleanup_control" {
				if len(selected) != 3 {
					t.Fatal("separate cleanup required for mutation")
				}
				selected = selected[:2]
			}
			f := newHookFixture(t, selected)
			if name == "sed_failure" {
				if err := os.Remove(filepath.Join(f.root, "plugin.json")); err != nil {
					t.Fatal(err)
				}
				f.write("plugin.json.bak", []byte("preserve on rewrite failure\n"), 0600)
			}
			if name == "cleanup_failure" {
				helpers := filepath.Join(f.root, "helpers")
				if err := os.Mkdir(helpers, 0700); err != nil {
					t.Fatal(err)
				}
				// Inert fault injection only at rm; successful cleanup cases use real rm.
				f.write("helpers/rm", []byte("#!/bin/sh\nprintf 'called' > cleanup-called\nexit 23\n"), 0700)
				f.env = append(f.env, "PATH="+helpers+":"+os.Getenv("PATH"))
			}
			extra := []string{}
			if name == "skipped_before_control" {
				extra = append(extra, "--skip=before")
			}
			code, out := f.run(extra...)
			switch name {
			case "sed_failure":
				if code == 0 || !strings.Contains(out, "hook failed") || !strings.Contains(out, "sed") {
					t.Fatalf("expected sed hook failure: %d %s", code, out)
				}
				if !bytes.Equal(hookRead(t, filepath.Join(f.root, "plugin.json.bak")), []byte("preserve on rewrite failure\n")) {
					t.Fatal("cleanup ran after sed failure")
				}
			case "cleanup_failure":
				if code == 0 || !strings.Contains(out, "hook failed") || !strings.Contains(out, "23") {
					t.Fatalf("expected cleanup hook failure: %d %s", code, out)
				}
				if string(hookRead(t, filepath.Join(f.root, "cleanup-called"))) != "called" {
					t.Fatal("cleanup fault boundary not reached")
				}
				f.expectRewritten()
				f.backup(true)
			case "baseline_control", "omitted_cleanup_control":
				if code != 0 {
					t.Fatalf("control failed before cleanup assertion: %d %s", code, out)
				}
				f.expectRewritten()
				f.backup(true)
				t.Log("expected regression detected: successful native engine leaves backup")
			case "skipped_before_control":
				if code != 0 {
					t.Fatal(out)
				}
				if !bytes.Equal(hookRead(t, filepath.Join(f.root, "plugin.json")), f.original) {
					t.Fatal("skip-before control unexpectedly rewrote manifest")
				}
				t.Log("expected regression detected: skipped hook leaves original manifest")
			default:
				if code != 0 {
					t.Fatal(out)
				}
				f.expectRewritten()
				f.backup(false)
				if name == "repeat" {
					first := hookRead(t, filepath.Join(f.root, "plugin.json"))
					code, out = f.run()
					if code != 0 {
						t.Fatal(out)
					}
					f.backup(false)
					if !bytes.Equal(first, hookRead(t, filepath.Join(f.root, "plugin.json"))) {
						t.Fatal("repeat changed manifest")
					}
				}
			}
		})
	}
}
