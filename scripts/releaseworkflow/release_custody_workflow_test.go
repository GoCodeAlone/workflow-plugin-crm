//go:build unix

package releaseworkflow

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const custodyRepo = "GoCodeAlone/workflow-plugin-crm"
const custodyTag = "v0.1.5"
const custodySHA = "0123456789abcdef0123456789abcdef01234567"

type releaseAssetCustody struct {
	Name   string `json:"name"`
	Size   int    `json:"size"`
	Digest string `json:"digest"`
}

// The actual release steps are extracted with the existing runStep
// helper. No separately maintained shell implementation is exercised.
func releaseCustodySteps(t *testing.T) (string, string) {
	t.Helper()
	data, err := os.ReadFile(*workflowPath)
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(data)
	if strings.Count(workflow, "group: crm-release-${{ github.ref }}") != 1 || strings.Count(workflow, "cancel-in-progress: false") != 1 {
		t.Fatal("missing exact same-ref publication serialization")
	}
	last := -1
	for _, marker := range []string{
		"      - name: Verify all release binary Go toolchains",
		"      - name: Verify capabilities (runtime truth-check)",
		"      - name: Verify shipped plugin.json carries tag (post-build)",
		"      - name: Verify exact packaged archive custody",
		"      - name: Capture exact generated release asset custody",
		"      - name: Qualify exact uploaded draft and write receipt",
		"      - name: Upload exact draft custody receipt",
	} {
		if strings.Count(workflow, marker) != 1 || strings.Index(workflow, marker) <= last {
			t.Fatal("missing, repeated or reordered custody phase", marker)
		}
		last = strings.Index(workflow, marker)
	}
	_, capStep, _ := strings.Cut(workflow, "      - name: Capture exact generated release asset custody\n")
	capStep, _, _ = strings.Cut(capStep, "\n      - ")
	_, publishStep, _ := strings.Cut(workflow, "      - name: Qualify exact uploaded draft and write receipt\n")
	publishStep, _, _ = strings.Cut(publishStep, "\n      - name: Upload exact draft custody receipt")
	if strings.Contains(workflow, "--method PATCH") || strings.Contains(workflow, "repository-dispatch") || strings.Contains(workflow, "immutable-releases") {
		t.Fatal("hosted draft workflow has forbidden publication or admin authority")
	}
	if !strings.Contains(capStep, "        id: asset-custody\n") ||
		strings.Contains(capStep, "        if:") || strings.Contains(capStep, "        continue-on-error:") ||
		!strings.Contains(publishStep, "        if: ${{ success() }}\n") ||
		!strings.Contains(publishStep, "          GH_TOKEN: ${{ github.token }}\n") ||
		!strings.Contains(publishStep, "          EXPECTED_ASSET_CUSTODY: ${{ steps.asset-custody.outputs.assets }}\n") ||
		strings.Contains(publishStep, "        continue-on-error:") {
		t.Fatal("missing mandatory same-job custody and publish authority")
	}
	return runStep(t, "Capture exact generated release asset custody"), runStep(t, "Qualify exact uploaded draft and write receipt")
}

func custodyFixture(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("release custody shell fixtures qualify the Linux hosted release runner")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	// Expose only the exact tools used by the extracted workflow shell.
	// Never resolve or link gh: the only permitted gh is each fixture's
	// explicitly created synthetic stub. Missing/nonexecuting stubs cannot
	// fall back to an authenticated machine's ambient PATH.
	for _, name := range []string{"bash", "jq", "sha256sum", "wc", "grep", "tar", "gzip", "sort", "realpath", "cp", "mkdir", "find"} {
		found, err := exec.LookPath(name)
		if err != nil {
			t.Fatalf("required fixture tool %s: %v", name, err)
		}
		absolute, err := filepath.Abs(found)
		if err != nil {
			t.Fatal(err)
		}
		real, err := filepath.EvalSymlinks(absolute)
		if err != nil || !filepath.IsAbs(real) {
			t.Fatalf("cannot resolve fixture tool %s: %v", name, err)
		}
		info, err := os.Lstat(real)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			t.Fatalf("nonregular or nonexecutable fixture tool %s", name)
		}
		if err := os.Symlink(real, filepath.Join(dir, "bin", name)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func writeCustodyFixture(t *testing.T, dir string) []releaseAssetCustody {
	t.Helper()
	var assets []releaseAssetCustody
	var checks strings.Builder
	for _, osName := range []string{"darwin", "linux", "windows"} {
		for _, arch := range []string{"amd64", "arm64"} {
			name := "workflow-plugin-crm-" + osName + "-" + arch + ".tar.gz"
			data := []byte("synthetic archive for " + name + "\n")
			if err := os.WriteFile(filepath.Join(dir, "dist", name), data, 0600); err != nil {
				t.Fatal(err)
			}
			hash := fmt.Sprintf("%x", sha256.Sum256(data))
			fmt.Fprintf(&checks, "%s  %s\n", hash, name)
			assets = append(assets, releaseAssetCustody{name, len(data), "sha256:" + hash})
		}
	}
	data := []byte(checks.String())
	if err := os.WriteFile(filepath.Join(dir, "dist", "checksums.txt"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return append([]releaseAssetCustody{{"checksums.txt", len(data), fmt.Sprintf("sha256:%x", sha256.Sum256(data))}}, assets...)
}

func runCustodyShell(t *testing.T, dir, script string, env ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command(filepath.Join(dir, "bin", "bash"), "-c", script)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + filepath.Join(dir, "bin"), "HOME=" + dir, "TMPDIR=" + dir, "LC_ALL=C", "GITHUB_REPOSITORY=" + custodyRepo, "GITHUB_REF_NAME=" + custodyTag, "GITHUB_SHA=" + custodySHA, "GITHUB_OUTPUT=" + filepath.Join(dir, "output")}, env...)
	return cmd.CombinedOutput()
}
func TestReleaseAssetCustodyGatesGeneratedBytes(t *testing.T) {
	capture, _ := releaseCustodySteps(t)
	for _, kind := range []string{"exact", "missing", "empty", "symlink", "wrong-checksum", "extra-checksum", "extra-no-final-newline", "duplicate-checksum", "path-checksum"} {
		t.Run(kind, func(t *testing.T) {
			dir := custodyFixture(t)
			want := writeCustodyFixture(t, dir)
			archive := filepath.Join(dir, "dist", want[1].Name)
			var err error
			switch kind {
			case "missing":
				err = os.Remove(archive)
			case "empty":
				err = os.WriteFile(archive, nil, 0600)
			case "symlink":
				err = os.Remove(archive)
				if err == nil {
					err = os.Symlink(filepath.Join(dir, "dist", want[2].Name), archive)
				}
			case "wrong-checksum":
				err = os.WriteFile(archive, []byte("changed"), 0600)
			case "extra-checksum", "extra-no-final-newline", "duplicate-checksum", "path-checksum":
				f, e := os.OpenFile(filepath.Join(dir, "dist", "checksums.txt"), os.O_APPEND|os.O_WRONLY, 0600)
				if e != nil {
					t.Fatal(e)
				}
				extra := "unexpected extra checksum\n"
				switch kind {
				case "extra-no-final-newline":
					extra = "unexpected extra checksum"
				case "duplicate-checksum":
					extra = strings.TrimPrefix(want[1].Digest, "sha256:") + "  " + want[1].Name + "\n"
				case "path-checksum":
					extra = strings.TrimPrefix(want[1].Digest, "sha256:") + "  ../unexpected-path"
				}
				_, err = f.WriteString(extra)
				_ = f.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			out, err := runCustodyShell(t, dir, capture)
			path := filepath.Join(dir, "output")
			if kind != "exact" {
				if err == nil {
					t.Fatalf("accepted %s: %s", kind, out)
				}
				if b, e := os.ReadFile(path); e == nil && len(b) != 0 {
					t.Fatal("refused input emitted receipt")
				}
				return
			}
			if err != nil {
				t.Fatalf("capture: %v %s", err, out)
			}
			raw, e := os.ReadFile(path)
			if e != nil {
				t.Fatal(e)
			}
			var got []releaseAssetCustody
			if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(string(raw), "assets="))), &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != len(want) {
				t.Fatalf("got %v want %v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("receipt mismatch %v / %v", got[i], want[i])
				}
			}
		})
	}
}

func TestReleaseAssetCustodyRejectsUnqualifiedDraft(t *testing.T) {
	_, publish := releaseCustodySteps(t)
	var cases []string
	cases = append(cases, "exact", "annotated", "branch-collision", "branch-only", "foreign-ref", "annotated-wrong-object", "annotated-cycle", "drift-before-patch")
	for _, k := range []string{"wrong-tag", "wrong-commit", "unsigned-commit", "missing-asset", "extra-asset", "duplicate-asset", "wrong-digest", "wrong-size", "not-uploaded", "missing-digest", "prerelease", "missing-prerelease", "invalid-json", "multiple-json", "api-failure", "wrong-id"} {
		cases = append(cases, "pre-"+k)
	}
	for _, k := range []string{"wrong-id", "wrong-tag", "wrong-digest", "wrong-size", "missing-asset", "asset-id", "non-draft", "api-failure", "invalid-json"} {
		cases = append(cases, "final-draft-"+k)
	}
	cases = append(cases, "pre-non-draft", "pre-missing-release", "pre-duplicate-tag", "pre-no-receipt", "pre-malformed-receipt", "pre-missing-receipt-asset")
	for _, kind := range cases {
		t.Run(kind, func(t *testing.T) {
			dir := custodyFixture(t)
			want := writeCustodyFixture(t, dir)
			receipt, _ := json.Marshal(want)
			makeRelease := func(draft bool) map[string]any {
				assets := []map[string]any{}
				for i, a := range want {
					assets = append(assets, map[string]any{"name": a.Name, "size": a.Size, "digest": a.Digest, "id": i + 100, "state": "uploaded"})
				}
				r := map[string]any{"id": 12345, "tag_name": custodyTag, "draft": draft, "immutable": !draft, "prerelease": false, "assets": assets}
				if !draft {
					r["published_at"] = "2026-01-01T00:00:00Z"
				}
				return r
			}
			makeCommit := func() map[string]any {
				return map[string]any{"sha": custodySHA, "commit": map[string]any{"verification": map[string]any{"verified": true}}}
			}
			draft, published := makeRelease(true), makeRelease(false)
			preCommit, postCommit := makeCommit(), makeCommit()
			mutate := func(mode string, r, c map[string]any) {
				assets := r["assets"].([]map[string]any)
				switch mode {
				case "wrong-tag":
					r["tag_name"] = "v0.1.6"
				case "wrong-commit":
					c["sha"] = strings.Repeat("a", 40)
				case "unsigned-commit":
					c["commit"] = map[string]any{"verification": map[string]any{"verified": false}}
				case "missing-asset":
					r["assets"] = assets[:6]
				case "extra-asset":
					r["assets"] = append(assets, map[string]any{"name": "extra", "size": 1, "digest": "sha256:" + strings.Repeat("a", 64), "state": "uploaded"})
				case "duplicate-asset":
					assets[1] = assets[0]
				case "wrong-digest":
					assets[1]["digest"] = "sha256:" + strings.Repeat("b", 64)
				case "wrong-size":
					assets[1]["size"] = 1000
				case "asset-id":
					assets[1]["id"] = 900
				case "not-uploaded":
					assets[1]["state"] = "new"
				case "missing-digest":
					delete(assets[1], "digest")
				case "prerelease":
					r["prerelease"] = true
				case "missing-prerelease":
					delete(r, "prerelease")
				case "wrong-id":
					if strings.HasPrefix(kind, "pre-") {
						r["id"] = 0
					} else {
						r["id"] = 67890
					}
				case "non-draft":
					r["draft"] = false
				case "draft":
					r["draft"] = true
				case "mutable":
					r["immutable"] = false
				case "missing-immutable":
					delete(r, "immutable")
				case "missing-published-at":
					delete(r, "published_at")
				}
			}
			if strings.HasPrefix(kind, "pre-") {
				mutate(strings.TrimPrefix(kind, "pre-"), draft, preCommit)
			}
			if strings.HasPrefix(kind, "post-") {
				mutate(strings.TrimPrefix(kind, "post-"), published, postCommit)
			}
			// Real --paginate --slurp response is a single JSON array of page arrays.
			listing := [][]map[string]any{{draft, {"id": 99, "tag_name": "v0.1.4", "draft": false}}}
			if kind == "pre-missing-release" {
				listing = [][]map[string]any{{{"id": 99, "tag_name": "v0.1.4"}}}
			}
			if kind == "pre-duplicate-tag" {
				listing = append(listing, []map[string]any{draft})
			}
			switch kind {
			case "pre-no-receipt":
				receipt = nil
			case "pre-malformed-receipt":
				receipt = []byte("not-json")
			case "pre-missing-receipt-asset":
				receipt, _ = json.Marshal(want[:6])
			}
			dr, _ := json.Marshal(listing)
			finalDraft := makeRelease(true)
			if strings.HasPrefix(kind, "final-draft-") {
				mutate(strings.TrimPrefix(kind, "final-draft-"), finalDraft, makeCommit())
			}
			current, _ := json.Marshal(finalDraft)
			if kind == "final-draft-invalid-json" {
				current = []byte("not-json")
			}
			rel, _ := json.Marshal(published)
			pre, _ := json.Marshal(preCommit)
			post, _ := json.Marshal(postCommit)
			if kind == "pre-invalid-json" {
				dr = []byte("not-json")
			}
			if kind == "post-invalid-json" {
				rel = []byte("not-json")
			}
			if kind == "pre-multiple-json" {
				dr = append(append([]byte{}, dr...), append([]byte("\n"), dr...)...)
			}
			if kind == "post-multiple-json" {
				rel = append(append([]byte{}, rel...), append([]byte("\n"), rel...)...)
			}
			calls := filepath.Join(dir, "calls")
			stub := `#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == api && "$2" == --method ]]
case "$3:${@: -1}" in
  GET:repos/GoCodeAlone/workflow-plugin-crm/git/ref/tags/v0.1.5)
    echo ref >> "$CALLS"
    if [[ "$MODE" == branch-only ]]; then
      exit 9
    elif [[ "$MODE" == foreign-ref ]]; then
      printf '%s\n' '{"ref":"refs/heads/v0.1.5","object":{"type":"commit","sha":"0123456789abcdef0123456789abcdef01234567"}}'
    elif [[ "$MODE" == drift-before-patch ]] && grep -Fxq draft "$CALLS"; then
      printf '%s\n' '{"ref":"refs/tags/v0.1.5","object":{"type":"commit","sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}'
    elif [[ "$MODE" == annotated* ]]; then
      printf '%s\n' '{"ref":"refs/tags/v0.1.5","object":{"type":"tag","sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}'
    else
      printf '%s\n' '{"ref":"refs/tags/v0.1.5","object":{"type":"commit","sha":"0123456789abcdef0123456789abcdef01234567"}}'
    fi ;;
  GET:repos/GoCodeAlone/workflow-plugin-crm/git/tags/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb)
    echo peel >> "$CALLS"
    case "$MODE" in
      annotated-cycle) printf '%s\n' '{"sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","object":{"type":"tag","sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}' ;;
      annotated-wrong-object) printf '%s\n' '{"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","object":{"type":"commit","sha":"0123456789abcdef0123456789abcdef01234567"}}' ;;
      *) printf '%s\n' '{"sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","object":{"type":"commit","sha":"0123456789abcdef0123456789abcdef01234567"}}' ;;
    esac ;;
  GET:repos/GoCodeAlone/workflow-plugin-crm/commits/v0.1.5)
    # A same-named branch exists but must never be used as release authority.
    [[ "$MODE" == branch-collision ]] || exit 97
    printf '%s\n' '{"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","commit":{"verification":{"verified":true}}}' ;;
  GET:repos/GoCodeAlone/workflow-plugin-crm/commits/0123456789abcdef0123456789abcdef01234567)
    echo commit >> "$CALLS"
    if grep -Fxq patch "$CALLS"; then printf '%s\n' "$POST_COMMIT_JSON"; else printf '%s\n' "$PRE_COMMIT_JSON"; fi ;;
  'GET:repos/GoCodeAlone/workflow-plugin-crm/releases?per_page=100')
    echo draft >> "$CALLS"; [[ "$MODE" != pre-api-failure ]] || exit 9
    printf '%s\n' "$DRAFT_JSON" ;;
  GET:repos/GoCodeAlone/workflow-plugin-crm/releases/12345)
    [[ "$*" == 'api --method GET repos/GoCodeAlone/workflow-plugin-crm/releases/12345' ]]
    echo final-draft >> "$CALLS"; [[ "$MODE" != final-draft-api-failure ]] || exit 9
    printf '%s\n' "$CURRENT_DRAFT_JSON" ;;
  PATCH:*) echo patch >> "$CALLS"; exit 99 ;;
  *) exit 97 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "bin", "gh"), []byte(stub), 0700); err != nil {
				t.Fatal(err)
			}
			gitStub := "#!/bin/sh\ncase \"$*\" in\n  'rev-parse HEAD') echo " + custodySHA + " ;;\n  \"rev-parse HEAD^{tree}\") echo 0123456789abcdef0123456789abcdef01234567 ;;\n  'hash-object --no-filters .github/workflows/release.yml') echo 0123456789abcdef0123456789abcdef01234567 ;;\n  *) exit 99 ;;\nesac\n"
			if err := os.WriteFile(filepath.Join(dir, "bin", "git"), []byte(gitStub), 0700); err != nil {
				t.Fatal(err)
			}
			out, err := runCustodyShell(t, dir, publish, "EXPECTED_ASSET_CUSTODY="+string(receipt), "DRAFT_JSON="+string(dr), "CURRENT_DRAFT_JSON="+string(current), "RELEASE_JSON="+string(rel), "PRE_COMMIT_JSON="+string(pre), "POST_COMMIT_JSON="+string(post), "CALLS="+calls, "MODE="+kind, "GITHUB_EVENT_NAME=push", "GITHUB_REF=refs/tags/"+custodyTag, "GITHUB_RUN_ID=123", "GITHUB_RUN_ATTEMPT=1", "WORKFLOW_SHA="+custodySHA, "WORKFLOW_REF="+custodyRepo+"/.github/workflows/release.yml@refs/tags/"+custodyTag, "RUNNER_TEMP="+dir)
			if (kind == "exact" || kind == "annotated" || kind == "branch-collision") != (err == nil) {
				t.Fatalf("kind %s: %v %s", kind, err, out)
			}
			b, _ := os.ReadFile(calls)
			if strings.Contains(string(b), "patch\n") {
				t.Fatal("hosted workflow attempted PATCH")
			}
			good := kind == "exact" || kind == "annotated" || kind == "branch-collision"
			receiptPath := filepath.Join(dir, "crm-draft-receipt-123-1", "receipt.json")
			if good {
				data, readErr := os.ReadFile(receiptPath)
				if readErr != nil {
					t.Fatal(readErr)
				}
				var actual struct {
					Schema  string
					DraftID int `json:"draft_id"`
					Assets  []releaseAssetCustody
				}
				if e := json.Unmarshal(data, &actual); e != nil || actual.Schema != "crm-draft-custody.v2" || actual.DraftID != 12345 || len(actual.Assets) != 7 {
					t.Fatalf("invalid exact receipt: %v", e)
				}
			} else {
				if _, e := os.Stat(receiptPath); !os.IsNotExist(e) {
					t.Fatalf("refusal emitted receipt: %v", e)
				}
			}
			if (kind == "exact" || kind == "branch-collision") && string(b) != "ref\ncommit\ndraft\nref\ncommit\nfinal-draft\n" {
				t.Fatalf("wrong draft custody sequence %q", b)
			}
			if kind == "annotated" && string(b) != "ref\npeel\ncommit\ndraft\nref\npeel\ncommit\nfinal-draft\n" {
				t.Fatalf("wrong annotated draft sequence %q", b)
			}
			if strings.HasPrefix(kind, "final-draft-") && string(b) != "ref\ncommit\ndraft\nref\ncommit\nfinal-draft\n" {
				t.Fatalf("final draft drift %q", b)
			}
			if kind == "annotated-cycle" && strings.Count(string(b), "peel\n") != 4 {
				t.Fatalf("annotation peel not bounded: %q", b)
			}
		})
	}
}

func TestReleaseCoordinatorPreTagRequiresActualImmutablePolicy(t *testing.T) {
	script, err := filepath.Abs("../../scripts/check-release-immutability.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"exact", "empty-page", "no-pages", "disabled", "missing-setting", "malformed-setting", "multiple-setting", "denied", "wrong-main", "unsigned-main", "existing-tag", "existing-release", "bad-sha", "bad-tag"} {
		t.Run(kind, func(t *testing.T) {
			dir := custodyFixture(t)
			settings := `{"enabled":true,"enforced_by_owner":false}`
			main := fmt.Sprintf(`{"sha":%q,"commit":{"verification":{"verified":true}}}`, custodySHA)
			refs := `[]`
			releases := `[[{"tag_name":"v0.1.4","draft":false}]]`
			sha, tag := custodySHA, custodyTag
			switch kind {
			case "disabled":
				settings = `{"enabled":false}`
			case "missing-setting":
				settings = `{}`
			case "malformed-setting":
				settings = `{"enabled":"true"}`
			case "multiple-setting":
				settings = `{"enabled":false} {"enabled":true}`
			case "wrong-main":
				main = fmt.Sprintf(`{"sha":%q,"commit":{"verification":{"verified":true}}}`, strings.Repeat("a", 40))
			case "unsigned-main":
				main = fmt.Sprintf(`{"sha":%q,"commit":{"verification":{"verified":false}}}`, custodySHA)
			case "existing-tag":
				refs = `[{"ref":"refs/tags/v0.1.5"}]`
			case "existing-release":
				releases = `[[{"tag_name":"v0.1.5","draft":true}]]`
			case "no-pages":
				releases = `[]`
			case "empty-page":
				releases = `[[]]`
			case "bad-sha":
				sha = "main"
			case "bad-tag":
				tag = "latest"
			}
			stub := `#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == api && "$2" == --method && "$3" == GET ]]
case "${@: -1}" in
  repos/GoCodeAlone/workflow-plugin-crm/immutable-releases) [[ "$MODE" != denied ]] || exit 9; printf '%s\n' "$SETTINGS_JSON" ;;
  repos/GoCodeAlone/workflow-plugin-crm/commits/main) printf '%s\n' "$MAIN_JSON" ;;
  repos/GoCodeAlone/workflow-plugin-crm/git/matching-refs/tags/v0.1.5) printf '%s\n' "$REFS_JSON" ;;
  'repos/GoCodeAlone/workflow-plugin-crm/releases?per_page=100') printf '%s\n' "$RELEASES_JSON" ;;
  *) exit 97 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "bin", "gh"), []byte(stub), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(filepath.Join(dir, "bin", "bash"), script, sha, tag)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + filepath.Join(dir, "bin"), "HOME=" + dir, "TMPDIR=" + dir, "LC_ALL=C", "MODE=" + kind, "SETTINGS_JSON=" + settings, "MAIN_JSON=" + main, "REFS_JSON=" + refs, "RELEASES_JSON=" + releases}
			out, err := cmd.CombinedOutput()
			if (kind == "exact" || kind == "empty-page") != (err == nil) {
				t.Fatalf("%s: %v %s", kind, err, out)
			}
		})
	}
}

func TestReleaseAssetCustodyNoAmbientGH(t *testing.T) {
	_, publish := releaseCustodySteps(t)
	script, err := filepath.Abs("../../scripts/check-release-immutability.sh")
	if err != nil {
		t.Fatal(err)
	}
	ambient := t.TempDir()
	receipt := filepath.Join(ambient, "gh.called")
	// This sentinel is deliberately not in the fixture's tool allowlist.
	// It records any regression to an ambient PATH, without making an API call.
	if err := os.WriteFile(filepath.Join(ambient, "gh"), []byte("#!/bin/sh\nprintf called > \"$0.called\"\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", ambient+":"+os.Getenv("PATH"))
	for _, phase := range []string{"publish", "pretag"} {
		for _, mode := range []string{"missing", "nonexecutable"} {
			t.Run(phase+"/"+mode, func(t *testing.T) {
				dir := custodyFixture(t)
				if mode == "nonexecutable" {
					if err := os.WriteFile(filepath.Join(dir, "bin", "gh"), []byte("#!/bin/sh\nexit 99\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				var runErr error
				if phase == "publish" {
					want := writeCustodyFixture(t, dir)
					data, err := json.Marshal(want)
					if err != nil {
						t.Fatal(err)
					}
					_, runErr = runCustodyShell(t, dir, publish, "EXPECTED_ASSET_CUSTODY="+string(data))
				} else {
					cmd := exec.Command(filepath.Join(dir, "bin", "bash"), script, custodySHA, custodyTag)
					cmd.Dir = dir
					cmd.Env = []string{"PATH=" + filepath.Join(dir, "bin"), "HOME=" + dir, "TMPDIR=" + dir, "LC_ALL=C"}
					_, runErr = cmd.CombinedOutput()
				}
				if runErr == nil {
					t.Fatal("publication/pretag accepted absent fixture gh")
				}
				if _, err := os.Stat(receipt); !os.IsNotExist(err) {
					t.Fatalf("ambient gh reached: %v", err)
				}
			})
		}
	}
}

func TestReleasePackagedArchiveCustody(t *testing.T) {
	step := runStep(t, "Verify exact packaged archive custody")
	for _, mode := range []string{"exact", "missing-platform", "duplicate-platform", "wrong-build-id", "path-alias", "wrong-manifest", "wrong-binary", "extra-member", "duplicate-member", "symlink-member", "wrong-stamp", "symlink-archive", "wrong-contracts", "wrong-license"} {
		t.Run(mode, func(t *testing.T) {
			dir := custodyFixture(t)
			manifest := []byte(`{"name":"workflow-plugin-crm","version":"0.1.5"}`)
			if mode == "wrong-stamp" {
				manifest = []byte(`{"name":"workflow-plugin-crm","version":"0.1.4"}`)
			}
			if err := os.WriteFile(filepath.Join(dir, "plugin.json"), manifest, 0600); err != nil {
				t.Fatal(err)
			}
			contracts, license := []byte("synthetic contract bytes"), []byte("synthetic license bytes")
			for path, data := range map[string][]byte{"plugin.contracts.json": contracts, "LICENSE": license} {
				if err := os.WriteFile(filepath.Join(dir, path), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			var inventory []map[string]any
			for _, osName := range []string{"darwin", "linux", "windows"} {
				for _, arch := range []string{"amd64", "arm64"} {
					first := osName == "darwin" && arch == "amd64"
					binary := []byte("synthetic binary " + osName + "/" + arch)
					name := "workflow-plugin-crm"
					if osName == "windows" {
						name += ".exe"
					}
					rel := "dist/" + osName + "-" + arch + "/" + name
					abs := filepath.Join(dir, rel)
					if err := os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(abs, binary, 0700); err != nil {
						t.Fatal(err)
					}
					id := "workflow-plugin-crm"
					path := rel
					if first && mode == "wrong-build-id" {
						id = "other"
					}
					if first && mode == "path-alias" {
						path = "dist/../" + rel
					}
					record := map[string]any{"type": "Binary", "name": name, "goos": osName, "goarch": arch, "path": path, "extra": map[string]any{"ID": id}}
					if !(first && mode == "missing-platform") {
						inventory = append(inventory, record)
					}
					if first && mode == "duplicate-platform" {
						inventory = append(inventory, record)
					}
					archive := filepath.Join(dir, "dist", "workflow-plugin-crm-"+osName+"-"+arch+".tar.gz")
					f, err := os.Create(archive)
					if err != nil {
						t.Fatal(err)
					}
					gz := gzip.NewWriter(f)
					tw := tar.NewWriter(gz)
					write := func(name string, data []byte, typ byte) {
						t.Helper()
						h := &tar.Header{Name: name, Mode: 0600, Size: int64(len(data)), Typeflag: typ}
						if typ == tar.TypeSymlink {
							h.Size = 0
							h.Linkname = "workflow-plugin-crm"
						}
						if err := tw.WriteHeader(h); err != nil {
							t.Fatal(err)
						}
						if typ == tar.TypeReg {
							if _, err := tw.Write(data); err != nil {
								t.Fatal(err)
							}
						}
					}
					archivedBinary, archivedManifest := binary, manifest
					if first && mode == "wrong-binary" {
						archivedBinary = []byte("other binary")
					}
					if first && mode == "wrong-manifest" {
						archivedManifest = []byte(`{"name":"workflow-plugin-crm","version":"other"}`)
					}
					write(name, archivedBinary, tar.TypeReg)
					if first && mode == "symlink-member" {
						write("plugin.json", nil, tar.TypeSymlink)
					} else {
						write("plugin.json", archivedManifest, tar.TypeReg)
					}
					archivedContracts, archivedLicense := contracts, license
					if first && mode == "wrong-contracts" {
						archivedContracts = []byte("other")
					}
					if first && mode == "wrong-license" {
						archivedLicense = []byte("other")
					}
					write("plugin.contracts.json", archivedContracts, tar.TypeReg)
					write("LICENSE", archivedLicense, tar.TypeReg)
					if first && mode == "extra-member" {
						write("extra", []byte("extra"), tar.TypeReg)
					}
					if first && mode == "duplicate-member" {
						write(name, archivedBinary, tar.TypeReg)
					}
					if err := tw.Close(); err != nil {
						t.Fatal(err)
					}
					if err := gz.Close(); err != nil {
						t.Fatal(err)
					}
					if err := f.Close(); err != nil {
						t.Fatal(err)
					}
					if first && mode == "symlink-archive" {
						if err := os.Rename(archive, archive+".real"); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(archive+".real", archive); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			data, err := json.Marshal(inventory)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "dist", "artifacts.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			out, err := runCustodyShell(t, dir, step)
			if (mode == "exact") != (err == nil) {
				t.Fatalf("archive custody %s: %v %s", mode, err, out)
			}
		})
	}
}

func TestReleaseTrackedSourceCustody(t *testing.T) {
	pre := runStep(t, "Verify pristine tracked release source")
	post := runStep(t, "Verify only canonical manifest stamp changed")
	for _, mode := range []string{"exact", "pre-dirty", "pre-untracked", "pre-hidden", "post-dirty-module", "post-dirty-source", "post-wrong-stamp", "post-extra-change", "post-staged", "post-unchanged"} {
		t.Run(mode, func(t *testing.T) {
			dir := custodyFixture(t)
			for _, name := range []string{"git", "sed", "cut", "mktemp", "cmp", "rm"} {
				tool, e := exec.LookPath(name)
				if e != nil {
					t.Fatal(e)
				}
				tool, e = filepath.EvalSymlinks(tool)
				if e != nil || !filepath.IsAbs(tool) {
					t.Fatal("unsafe tool")
				}
				info, e := os.Lstat(tool)
				if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
					t.Fatal("unsafe tool")
				}
				if e = os.Symlink(tool, filepath.Join(dir, "bin", name)); e != nil {
					t.Fatal(e)
				}
			}
			git := func(args ...string) string {
				t.Helper()
				c := exec.Command(filepath.Join(dir, "bin", "git"), args...)
				c.Dir = dir
				c.Env = []string{"PATH=" + filepath.Join(dir, "bin"), "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid"}
				b, e := c.CombinedOutput()
				if e != nil {
					t.Fatalf("local fixture git: %v %s", e, b)
				}
				return strings.TrimSpace(string(b))
			}
			write := func(name, body string) {
				t.Helper()
				if e := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); e != nil {
					t.Fatal(e)
				}
			}
			git("init", "-q")
			write(".gitignore", "bin/\ndist/\n")
			write("plugin.json", `{"name": "workflow-plugin-crm", "version": "0.1.4"}`+"\n")
			write("go.mod", "module fixture\n")
			write("go.sum", "fixture\n")
			write("source.go", "package fixture\n")
			git("add", ".")
			git("-c", "commit.gpgSign=false", "commit", "-qm", "fixture")
			sha := git("rev-parse", "HEAD")
			env := []string{"GITHUB_SHA=" + sha, "RUNNER_TEMP=" + dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
			switch mode {
			case "pre-dirty":
				write("source.go", "dirty")
			case "pre-untracked":
				write("extra.go", "package extra")
			case "pre-hidden":
				git("update-index", "--assume-unchanged", "source.go")
			}
			b, e := runCustodyShell(t, dir, pre, env...)
			if strings.HasPrefix(mode, "pre-") {
				if e == nil {
					t.Fatal("dirty prebuild accepted")
				}
				return
			}
			if e != nil {
				t.Fatalf("clean prebuild refused %v %s", e, b)
			}
			// Use a separate temp outside the source checkout so owned guard scratch is not untracked.
			env[1] = "RUNNER_TEMP=" + t.TempDir()
			if mode != "post-unchanged" {
				write("plugin.json", `{"name": "workflow-plugin-crm", "version": "0.1.5"}`+"\n")
			}
			switch mode {
			case "post-dirty-module":
				write("go.sum", "different")
			case "post-dirty-source":
				write("source.go", "dirty")
			case "post-wrong-stamp":
				write("plugin.json", `{"name": "workflow-plugin-crm", "version": "0.1.6"}`+"\n")
			case "post-extra-change":
				write("extra.go", "package extra")
			case "post-staged":
				git("add", "plugin.json")
			}
			b, e = runCustodyShell(t, dir, post, env...)
			if (e == nil) != (mode == "exact") {
				t.Fatalf("source custody %v: %s", e, b)
			}
		})
	}
}
