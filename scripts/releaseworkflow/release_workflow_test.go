//go:build unix

// Package releaseworkflow tests the actual release shell steps offline. Native
// Bash, jq and shasum remain real; transport and CLI fixtures are inert. Fixture
// digests never qualify the production wfctl binary or publisher provenance.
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
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	wfctlSHA     = "046b445cf14ba53d7b4185b43ebd20528a7c118b33dcb8a7c38cd5094e274fb0"
	wfctlURL     = "https://github.com/GoCodeAlone/workflow/releases/download/v0.63.2/wfctl-linux-amd64"
	helperMarker = "crm-release-fixture-v1"
)

var workflowPath = flag.String("release-workflow", "../../.github/workflows/release.yml", "workflow under test; override for baseline and mutation controls")

// Reuse this test executable rather than compiling or depending on another
// interpreter for fixtures. Dispatch before parsing curl/wfctl arguments.
func TestMain(m *testing.M) {
	if os.Getenv("CRM_RELEASE_HELPER") == helperMarker {
		os.Exit(runHelper())
	}
	os.Exit(m.Run())
}

func runHelper() int {
	root := os.Getenv("CRM_RELEASE_FIXTURE_ROOT")
	marker, err := os.ReadFile(filepath.Join(root, ".fixture"))
	if err != nil || string(marker) != helperMarker {
		return 90
	}
	name, args := filepath.Base(os.Args[0]), os.Args[1:]
	expected := filepath.Join(root, "helpers", name)
	switch name {
	case "curl", "uname", "chmod", "install":
	case "wfctl":
		expected = filepath.Join(root, "runner temp", "wfctl-bin", "wfctl")
	default:
		return 90
	}
	// Bash may preserve the bare command name after resolving it through PATH.
	// wfctl is invoked by its absolute fixture path, never through PATH.
	if os.Args[0] != expected && (name == "wfctl" || os.Args[0] != name) {
		return 90
	}
	write := func(path string, data []byte) int {
		if os.WriteFile(path, data, 0600) != nil {
			return 90
		}
		return 0
	}
	switch name {
	case "curl":
		if len(args) == 0 || args[len(args)-1] != wfctlURL {
			return 90
		}
		output := ""
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-o" {
				output = args[i+1]
			}
		}
		if output == "" {
			return 90
		}
		switch os.Getenv("FIXTURE_MODE") {
		case "error":
			return 22
		case "partial":
			if write(output, []byte("partial")) != 0 {
				return 90
			}
			return 22
		case "success":
			data, err := os.ReadFile(filepath.Join(root, "payload"))
			if err != nil {
				return 90
			}
			return write(output, data)
		default:
			return 90
		}
	case "uname":
		if !reflect.DeepEqual(args, []string{"-m"}) {
			return 90
		}
		fmt.Println(os.Getenv("FIXTURE_ARCH"))
		return 0
	case "wfctl":
		data, err := json.Marshal(args)
		if err != nil {
			return 90
		}
		if write(filepath.Join(root, "invocation.json"), data) != 0 {
			return 90
		}
		code, err := strconv.Atoi(os.Getenv("FIXTURE_EXIT"))
		if err != nil {
			return 90
		}
		return code
	default: // Record permission changes, then delegate to the real native tool.
		log, err := os.OpenFile(filepath.Join(root, "permissions.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return 90
		}
		err = json.NewEncoder(log).Encode(os.Args)
		closeErr := log.Close()
		if err != nil || closeErr != nil {
			return 90
		}
		actual := os.Getenv("REAL_" + strings.ToUpper(name))
		if !filepath.IsAbs(actual) || actual == os.Args[0] {
			return 90
		}
		cmd := exec.Command(actual, args...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return exit.ExitCode()
			}
			return 90
		}
		return 0
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func unique(t *testing.T, lines []string, marker string) int {
	t.Helper()
	index := -1
	for i, line := range lines {
		if line == marker {
			if index >= 0 {
				t.Fatalf("duplicate %q", marker)
			}
			index = i
		}
	}
	if index < 0 {
		t.Fatalf("missing %q", marker)
	}
	return index
}

func releaseJob(t *testing.T) []string {
	t.Helper()
	lines := strings.Split(string(read(t, *workflowPath)), "\n")
	start := unique(t, lines, "  release:") + 1
	jobHeader := regexp.MustCompile(`^  [A-Za-z0-9_-]+:$`)
	for i := start; i < len(lines); i++ {
		if jobHeader.MatchString(lines[i]) {
			return lines[start:i]
		}
	}
	return lines[start:]
}

func releaseStep(t *testing.T, marker string) []string {
	t.Helper()
	job := releaseJob(t)
	start := unique(t, job, marker) + 1
	for i := start; i < len(job); i++ {
		if strings.HasPrefix(job[i], "      - ") {
			return job[start:i]
		}
	}
	return job[start:]
}

func runStep(t *testing.T, name string) string {
	t.Helper()
	lines := releaseStep(t, "      - name: "+name)
	start := unique(t, lines, "        run: |") + 1
	var body []string
	for _, line := range lines[start:] {
		if line != "" && !strings.HasPrefix(line, "          ") {
			break
		}
		body = append(body, strings.TrimPrefix(line, "          "))
	}
	if len(body) == 0 {
		t.Fatal("empty shell step")
	}
	return strings.Join(body, "\n") + "\n"
}

type fixture struct {
	t                            *testing.T
	root, runner, cwd, cli, bash string
	env                          []string
	uncertain                    bool
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	tools := map[string]string{}
	for _, name := range []string{"bash", "jq", "shasum", "chmod", "install"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		tools[name] = path
	}
	root, err := os.MkdirTemp("", "crm release fixture ")
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, root: root, runner: filepath.Join(root, "runner temp"), cwd: filepath.Join(root, "checkout"), bash: tools["bash"]}
	t.Cleanup(func() {
		if f.uncertain {
			t.Logf("retaining uncertain command fixtures: %s", root)
			return
		}
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
			return
		}
		if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("fixture cleanup unverified: %v", err)
		}
	})
	f.cli = filepath.Join(f.runner, "wfctl-bin", "wfctl")
	helpers := filepath.Join(root, "helpers")
	for _, path := range []string{helpers, filepath.Dir(f.cli), filepath.Join(f.cwd, "dist")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.write(filepath.Join(root, ".fixture"), []byte(helperMarker), 0600)
	f.write(filepath.Join(root, "payload"), []byte("#!/bin/sh\nprintf 'download executed' > \"$FIXTURE_LOG\"\n"), 0600)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"curl", "uname", "chmod", "install", "wfctl"} {
		path := filepath.Join(helpers, name)
		if name == "wfctl" {
			path = f.cli
		}
		if err := os.Symlink(self, path); err != nil {
			t.Fatal(err)
		}
	}
	f.env = []string{
		"PATH=" + helpers + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + root, "TMPDIR=" + root, "RUNNER_TEMP=" + f.runner, "LC_ALL=C",
		"CRM_RELEASE_HELPER=" + helperMarker, "CRM_RELEASE_FIXTURE_ROOT=" + root, "FIXTURE_LOG=" + filepath.Join(root, "invocation.json"),
		"FIXTURE_MODE=success", "FIXTURE_ARCH=x86_64", "FIXTURE_EXIT=0", "REAL_CHMOD=" + tools["chmod"], "REAL_INSTALL=" + tools["install"],
	}
	return f
}

func (f *fixture) write(path string, data []byte, mode os.FileMode) {
	f.t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) setenv(key, value string) {
	for i, item := range f.env {
		if strings.HasPrefix(item, key+"=") {
			f.env[i] = key + "=" + value
			return
		}
	}
	f.t.Fatalf("unknown fixture variable: %s", key)
}

func (f *fixture) execute(body string) (int, string) {
	f.t.Helper()
	body = strings.ReplaceAll(body, "${{ secrets.GITHUB_TOKEN }}", "offline-fixture-token")
	body = strings.ReplaceAll(body, "${{ runner.temp }}", "${RUNNER_TEMP}")
	if strings.Contains(body, "${{") {
		f.t.Fatal("unhandled workflow expression")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.bash, "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", body)
	cmd.Dir, cmd.Env, cmd.WaitDelay = f.cwd, f.env, time.Second
	// Observe pipe completion separately: a command's ExitError can otherwise
	// mask ErrWaitDelay. An uncertain completion must not count as a refusal.
	reader, writer, err := os.Pipe()
	if err != nil {
		f.t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		writer.Close()
		reader.Close()
		f.t.Fatalf("could not start fixture: %v", err)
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
			f.t.Fatalf("output completion uncertain; fixtures retained: %v", drainErr)
		}
	case <-time.After(time.Second):
		f.uncertain = true
		reader.Close()
		<-drained
		f.t.Fatal("output pipes remained open; fixtures retained")
	}
	if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) {
		f.uncertain = true
		f.t.Fatalf("command deadline/descendant completion uncertain; fixtures retained: %v\n%s", err, output.String())
	}
	if err == nil {
		return 0, output.String()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), output.String()
	}
	f.uncertain = true
	f.t.Fatalf("could not execute fixture: %v", err)
	return -1, output.String()
}

func (f *fixture) absent(path string) {
	f.t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		f.t.Fatalf("expected absent %s: %v", path, err)
	}
}

func (f *fixture) install(expected string) (int, string) {
	f.t.Helper()
	// Remove the helper symlink; installation must never overwrite our test binary.
	if err := os.Remove(f.cli); err != nil {
		f.t.Fatal(err)
	}
	return f.execute(strings.ReplaceAll(runStep(f.t, "Install wfctl v0.63.2"), wfctlSHA, expected))
}

func TestDownloadIntegrity(t *testing.T) {
	for _, name := range []string{"valid", "missing_digest", "mismatched_digest", "empty_download", "production_digest", "failed_download", "partial_download"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			payload := read(t, filepath.Join(f.root, "payload"))
			expected := fmt.Sprintf("%x", sha256.Sum256(payload))
			switch name {
			case "missing_digest":
				expected = ""
			case "mismatched_digest":
				expected = strings.Repeat("0", 64)
			case "empty_download":
				f.write(filepath.Join(f.root, "payload"), nil, 0600)
			case "production_digest":
				expected = wfctlSHA
			case "failed_download":
				f.setenv("FIXTURE_MODE", "error")
			case "partial_download":
				f.setenv("FIXTURE_MODE", "partial")
			}
			code, output := f.install(expected)
			if name == "valid" {
				if code != 0 {
					t.Fatalf("install exit %d: %s", code, output)
				}
				if !bytes.Equal(read(t, f.cli), payload) {
					t.Fatal("installed bytes changed")
				}
				info, err := os.Stat(f.cli)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode()&0111 == 0 {
					t.Fatal("installed file is not executable")
				}
			} else {
				if code == 0 {
					t.Fatal("invalid download accepted")
				}
				f.absent(f.cli)
				f.absent(filepath.Join(f.root, "permissions.jsonl"))
			}
			f.absent(filepath.Join(f.root, "invocation.json"))
			paths, err := filepath.Glob(filepath.Join(f.runner, "wfctl-download.*"))
			if err != nil || len(paths) != 0 {
				t.Fatalf("download staging cleanup: %v %v", paths, err)
			}
		})
	}
}

func TestCapabilityValidation(t *testing.T) {
	for _, name := range []string{"valid_amd64", "valid_arm64", "empty_inventory", "wrong_architecture", "missing_inventory", "malformed_inventory", "missing_binary", "empty_binary", "nonexecutable_binary", "directory_binary", "null_path", "ambiguous_binary", "verifier_failure"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			binary := filepath.Join(f.cwd, "dist", "linux fixture", "workflow-plugin-crm")
			if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
				t.Fatal(err)
			}
			data, mode := []byte("inert plugin fixture\n"), os.FileMode(0755)
			if name == "empty_binary" {
				data = nil
			}
			if name == "nonexecutable_binary" {
				mode = 0644
			}
			if name == "directory_binary" {
				if err := os.Mkdir(binary, 0700); err != nil {
					t.Fatal(err)
				}
			} else if name != "missing_binary" {
				f.write(binary, data, mode)
			}
			entry := map[string]any{"name": "workflow-plugin-crm", "type": "Binary", "goos": "linux", "goarch": "amd64", "path": binary}
			if name == "valid_arm64" || name == "wrong_architecture" {
				entry["goarch"] = "arm64"
			}
			if name == "valid_arm64" {
				f.setenv("FIXTURE_ARCH", "aarch64")
			}
			if name == "null_path" {
				entry["path"] = nil
			}
			entries := []map[string]any{entry}
			if name == "ambiguous_binary" {
				entries = append(entries, entry)
			}
			if name == "empty_inventory" {
				entries = []map[string]any{}
			}
			inventory, err := json.Marshal(entries)
			if err != nil {
				t.Fatal(err)
			}
			if name == "malformed_inventory" {
				inventory = []byte("{")
			}
			if name != "missing_inventory" {
				f.write(filepath.Join(f.cwd, "dist", "artifacts.json"), inventory, 0600)
			}
			if name == "verifier_failure" {
				f.setenv("FIXTURE_EXIT", "7")
			}
			code, output := f.execute(runStep(t, "Verify capabilities (runtime truth-check)"))
			if name == "valid_amd64" || name == "valid_arm64" || name == "verifier_failure" {
				want := 0
				if name == "verifier_failure" {
					want = 7
				}
				if code != want {
					t.Fatalf("verifier exit %d, want %d: %s", code, want, output)
				}
				var args []string
				if err := json.Unmarshal(read(t, filepath.Join(f.root, "invocation.json")), &args); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(args, []string{"plugin", "verify-capabilities", "--binary", binary, "."}) {
					t.Fatalf("argument boundaries: %q", args)
				}
			} else {
				if code == 0 {
					t.Fatal("invalid artifact accepted")
				}
				f.absent(filepath.Join(f.root, "invocation.json"))
			}
		})
	}
}

func TestProductionAssetPin(t *testing.T) {
	body := runStep(t, "Install wfctl v0.63.2")
	if strings.Count(body, wfctlSHA) != 1 || !strings.Contains(body, wfctlURL) {
		t.Fatal("production asset identity changed")
	}
}

func TestReleaseGo(t *testing.T) {
	step := releaseStep(t, "      - uses: actions/setup-go@v6")
	unique(t, step, "          go-version: '1.27.4'")
	for _, line := range step {
		if strings.Contains(line, "go-version-file:") {
			t.Fatal("release toolchain is not pinned")
		}
	}
}

func TestGuardGating(t *testing.T) {
	for _, line := range releaseJob(t) {
		if strings.HasPrefix(line, "    continue-on-error:") {
			t.Fatal("release ignores failures")
		}
	}
	for _, name := range []string{"Install wfctl v0.63.2", "Verify capabilities (runtime truth-check)"} {
		step := releaseStep(t, "      - name: "+name)
		unique(t, step, "        shell: bash")
		for _, line := range step {
			if strings.HasPrefix(line, "        if:") || strings.HasPrefix(line, "        continue-on-error:") {
				t.Fatalf("guard skipped or ignored: %s", line)
			}
		}
	}
	publish := releaseStep(t, "      - name: Publish GitHub release")
	unique(t, publish, "        if: ${{ success() }}")
	for _, line := range publish {
		if strings.HasPrefix(line, "        continue-on-error:") {
			t.Fatal("publication ignores failures")
		}
	}
}

func TestReleasePhaseOrder(t *testing.T) {
	job, last := releaseJob(t), -1
	for _, marker := range []string{
		"      - name: Install wfctl v0.63.2",
		"      - name: Validate plugin contract for publish (pre-build)",
		"      - uses: goreleaser/goreleaser-action@v7",
		"      - name: Verify capabilities (runtime truth-check)",
		"      - name: Verify shipped plugin.json carries tag (post-build)",
		"      - name: Publish GitHub release",
	} {
		index := unique(t, job, marker)
		if index <= last {
			t.Fatal("release phases reordered")
		}
		last = index
	}
}
