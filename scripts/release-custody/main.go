// Command release-custody verifies an exact CRM draft release produced by the
// ordinary tag workflow. It never obtains credentials; gh uses the operator's
// existing authorized identity. Default is read-only. A separate explicit
// approved publish requires exclusive external-writer custody, fresh policy
// and direct ID verification; GitHub does not provide an atomic asset CAS.
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"debug/buildinfo"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const repo = "GoCodeAlone/workflow-plugin-crm"
const repoID int64 = 1200135474
const workflowID int64 = 255647356
const workflowPath = ".github/workflows/release.yml"
const apiRoot = "repos/" + repo + "/"
const maxMeta = 2 << 20
const maxReceipt = 128 << 10
const maxAsset = 24 << 20
const maxTotal = 128 << 20

var sha40 = regexp.MustCompile("^[0-9a-f]{40}$")
var digestPattern = regexp.MustCompile("^sha256:[0-9a-f]{64}$")
var tagPattern = regexp.MustCompile("^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$")

type selection struct {
	Tag, Commit, Tree, WorkflowBlob string
	Run, Job, Artifact, Draft       int64
}

func (s selection) valid() bool {
	return tagPattern.MatchString(s.Tag) && sha40.MatchString(s.Commit) && sha40.MatchString(s.Tree) && sha40.MatchString(s.WorkflowBlob) && s.Run > 0 && s.Job > 0 && s.Artifact > 0 && s.Draft > 0
}

type asset struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}
type receipt struct {
	Schema       string     `json:"schema"`
	Repository   string     `json:"repository"`
	Tag          string     `json:"tag"`
	Commit       string     `json:"commit"`
	Tree         string     `json:"tree"`
	WorkflowBlob string     `json:"workflow_blob"`
	WorkflowRef  string     `json:"workflow_ref"`
	Run          int64      `json:"run"`
	Attempt      int64      `json:"attempt"`
	DraftID      int64      `json:"draft_id"`
	Assets       []uploaded `json:"assets"`
}

func digest(b []byte) string  { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }
func fail(stage string) error { return fmt.Errorf("custody refused: %s", stage) }

// Decode only one JSON document, with no repeated or case-aliased object
// keys at any depth. A receipt additionally rejects unknown fields.
func decode(b []byte, dst any, exact bool) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 64 {
			return fail("JSON depth")
		}
		tok, err := d.Token()
		if err != nil {
			return fail("JSON token")
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for d.More() {
				k, e := d.Token()
				key, ok := k.(string)
				key = strings.ToLower(key)
				if e != nil || !ok || seen[key] {
					return fail("duplicate JSON key")
				}
				seen[key] = true
				if e = walk(depth + 1); e != nil {
					return e
				}
			}
			end, e := d.Token()
			if e != nil || end != json.Delim('}') {
				return fail("JSON object")
			}
		case json.Delim('['):
			for d.More() {
				if e := walk(depth + 1); e != nil {
					return e
				}
			}
			end, e := d.Token()
			if e != nil || end != json.Delim(']') {
				return fail("JSON array")
			}
		case json.Delim('}'), json.Delim(']'):
			return fail("JSON close")
		}
		return nil
	}
	if err := walk(0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fail("extra JSON")
	}
	d = json.NewDecoder(bytes.NewReader(b))
	if exact {
		d.DisallowUnknownFields()
	}
	if err := d.Decode(dst); err != nil {
		return fail("JSON shape")
	}
	return nil
}

type transport interface {
	read(string, int, bool) ([]byte, error)
	publish(int64) error
}
type ghTransport struct{ exe string }
type boundedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.max-b.buf.Len() {
		return 0, fail("response size")
	}
	return b.buf.Write(p)
}
func (g ghTransport) call(limit int, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, g.exe, args...)
	cmd.WaitDelay = 2 * time.Second
	out := &boundedBuffer{max: limit}
	cmd.Stdout = out
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return nil, fail("GitHub API unavailable")
	}
	return out.buf.Bytes(), nil
}
func (g ghTransport) read(path string, limit int, binary bool) ([]byte, error) {
	args := []string{"api", "--hostname", "github.com", "--method", "GET", "-H", "X-GitHub-Api-Version: 2026-03-10"}
	if path == "releases?per_page=100" {
		args = append(args, "--paginate", "--slurp")
	}
	if binary {
		// Release assets require octet-stream; Actions artifact ZIP downloads
		// use GitHub's default media type (octet-stream returns HTTP 415).
		switch {
		case strings.HasPrefix(path, "releases/assets/"):
			args = append(args, "-H", "Accept: application/octet-stream")
		case strings.HasPrefix(path, "actions/artifacts/") && strings.HasSuffix(path, "/zip"):
			// Retain the default Accept header for the artifact redirect.
		default:
			return nil, fail("unexpected binary endpoint")
		}
	}
	return g.call(limit, append(args, apiRoot+path)...)
}
func (g ghTransport) publish(id int64) error {
	_, err := g.call(maxMeta, "api", "--hostname", "github.com", "--method", "PATCH", "-H", "X-GitHub-Api-Version: 2026-03-10", "-F", "draft=false", apiRoot+fmt.Sprintf("releases/%d", id))
	if err != nil {
		return fail("publication acknowledgement unknown; stop, inspect exact ID, never retry blindly")
	}
	return nil
}
func readJSON(t transport, path string, dst any) error {
	b, e := t.read(path, maxMeta, false)
	if e != nil {
		return e
	}
	return decode(b, dst, false)
}

type gitObject struct{ Type, SHA string }
type gitRef struct {
	Ref    string
	Object gitObject
}
type tagObject struct {
	SHA    string
	Object gitObject
}
type commitInfo struct {
	SHA          string
	Tree         struct{ SHA string }
	Verification struct{ Verified *bool }
}
type contentInfo struct {
	SHA, Encoding, Content, Type, Path string
	Size                               int64
}

func gitBlob(b []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return fmt.Sprintf("%x", h.Sum(nil))
}
func sourceFile(t transport, s selection, path string) ([]byte, error) {
	var tree struct {
		SHA       string
		Truncated *bool
		Tree      []struct{ Path, Mode, Type, SHA string }
	}
	if e := readJSON(t, "git/trees/"+s.Tree+"?recursive=1", &tree); e != nil {
		return nil, e
	}
	if tree.SHA != s.Tree || tree.Truncated == nil || *tree.Truncated {
		return nil, fail("signed tree census")
	}
	var expected string
	for _, entry := range tree.Tree {
		if entry.Path != path {
			continue
		}
		if expected != "" || entry.Type != "blob" || entry.Mode != "100644" || !sha40.MatchString(entry.SHA) {
			return nil, fail("regular source tree entry")
		}
		expected = entry.SHA
	}
	if expected == "" {
		return nil, fail("missing source tree entry")
	}
	var c contentInfo
	if e := readJSON(t, "contents/"+path+"?ref="+s.Commit, &c); e != nil {
		return nil, e
	}
	if c.Encoding != "base64" || c.Type != "file" || c.Path != path || c.Size <= 0 || c.Size > maxMeta || c.SHA != expected {
		return nil, fail("source file metadata")
	}
	b, e := base64.StdEncoding.DecodeString(strings.ReplaceAll(c.Content, "\n", ""))
	if e != nil || int64(len(b)) != c.Size || gitBlob(b) != c.SHA {
		return nil, fail("source file bytes")
	}
	return b, nil
}
func source(t transport, s selection) error {
	var main, tag gitRef
	if e := readJSON(t, "git/ref/heads/main", &main); e != nil {
		return e
	}
	if main.Ref != "refs/heads/main" || main.Object.Type != "commit" || main.Object.SHA != s.Commit {
		return fail("current signed main changed")
	}
	if e := readJSON(t, "git/ref/tags/"+s.Tag, &tag); e != nil {
		return e
	}
	if tag.Ref != "refs/tags/"+s.Tag {
		return fail("tag ref")
	}
	o := tag.Object
	for i := 0; i < 4 && o.Type == "tag"; i++ {
		if !sha40.MatchString(o.SHA) {
			return fail("tag object")
		}
		var v tagObject
		if e := readJSON(t, "git/tags/"+o.SHA, &v); e != nil {
			return e
		}
		if v.SHA != o.SHA {
			return fail("tag identity")
		}
		o = v.Object
	}
	if o.Type != "commit" || o.SHA != s.Commit {
		return fail("exact tag source")
	}
	var c commitInfo
	if e := readJSON(t, "git/commits/"+s.Commit, &c); e != nil {
		return e
	}
	if c.SHA != s.Commit || c.Tree.SHA != s.Tree || c.Verification.Verified == nil || !*c.Verification.Verified {
		return fail("signed commit/tree")
	}
	b, e := sourceFile(t, s, workflowPath)
	if e != nil {
		return e
	}
	if gitBlob(b) != s.WorkflowBlob {
		return fail("workflow blob")
	}
	return nil
}
func policy(t transport) error {
	var v struct{ Enabled *bool }
	if e := readJSON(t, "immutable-releases", &v); e != nil {
		return e
	}
	if v.Enabled == nil || !*v.Enabled {
		return fail("immutable policy disabled or unknown")
	}
	return nil
}

type repoIdentity struct {
	ID       int64
	FullName string `json:"full_name"`
}
type runInfo struct {
	ID                              int64
	WorkflowID                      int64 `json:"workflow_id"`
	RunAttempt                      int64 `json:"run_attempt"`
	Event, Path, Status, Conclusion string
	HeadBranch                      string `json:"head_branch"`
	HeadSHA                         string `json:"head_sha"`
	Repository                      repoIdentity
	HeadRepository                  repoIdentity `json:"head_repository"`
}

func validateRun(s selection, v runInfo) error {
	if v.ID != s.Run || v.WorkflowID != workflowID || v.RunAttempt != 1 || v.Event != "push" || v.Path != workflowPath || v.HeadBranch != s.Tag || v.HeadSHA != s.Commit || v.Status != "completed" || v.Conclusion != "success" || v.Repository.ID != repoID || v.Repository.FullName != repo || v.HeadRepository.ID != repoID || v.HeadRepository.FullName != repo {
		return fail("exact successful tag workflow run")
	}
	return nil
}

type jobInfo struct {
	ID                       int64
	RunID                    int64  `json:"run_id"`
	RunAttempt               int64  `json:"run_attempt"`
	HeadSHA                  string `json:"head_sha"`
	Name, Status, Conclusion string
	Steps                    []struct{ Name, Status, Conclusion string }
}

var requiredSteps = []string{"Run actions/checkout@v6", "Run actions/setup-go@v6", "Verify exact Go toolchain", "Install wfctl v0.63.2", "Validate plugin contract for publish (pre-build)", "Verify pristine tracked release source", "Run goreleaser/goreleaser-action@v7", "Verify only canonical manifest stamp changed", "Verify all release binary Go toolchains", "Verify capabilities (runtime truth-check)", "Verify shipped plugin.json carries tag (post-build)", "Verify exact packaged archive custody", "Capture exact generated release asset custody", "Qualify exact uploaded draft and write receipt", "Upload exact draft custody receipt"}

func validateJob(s selection, v jobInfo) error {
	if v.ID != s.Job || v.RunID != s.Run || v.RunAttempt != 1 || v.HeadSHA != s.Commit || v.Name != "release" || v.Status != "completed" || v.Conclusion != "success" {
		return fail("exact successful release job")
	}
	at := 0
	for _, step := range v.Steps {
		if slices.Contains(requiredSteps, step.Name) {
			if at >= len(requiredSteps) || step.Name != requiredSteps[at] || step.Status != "completed" || step.Conclusion != "success" {
				return fail("mandatory release step")
			}
			at++
		}
	}
	if at != len(requiredSteps) {
		return fail("missing mandatory release steps")
	}
	return nil
}

type artifactInfo struct {
	ID           int64
	Name, Digest string
	Size         int64 `json:"size_in_bytes"`
	Expired      *bool
	ExpiresAt    time.Time `json:"expires_at"`
	WorkflowRun  struct {
		ID               int64
		RepositoryID     int64  `json:"repository_id"`
		HeadRepositoryID int64  `json:"head_repository_id"`
		HeadSHA          string `json:"head_sha"`
		HeadBranch       string `json:"head_branch"`
	} `json:"workflow_run"`
}

func validateArtifact(s selection, a artifactInfo) error {
	if a.ID != s.Artifact || a.Name != fmt.Sprintf("crm-draft-receipt-%d-1", s.Run) || a.Size <= 0 || a.Size > maxReceipt || a.Expired == nil || *a.Expired || !a.ExpiresAt.After(time.Now()) || !digestPattern.MatchString(a.Digest) || a.WorkflowRun.ID != s.Run || a.WorkflowRun.RepositoryID != repoID || a.WorkflowRun.HeadRepositoryID != repoID || a.WorkflowRun.HeadSHA != s.Commit || a.WorkflowRun.HeadBranch != s.Tag {
		return fail("exact run-scoped receipt artifact")
	}
	return nil
}
func expectedNames() []string {
	out := []string{"checksums.txt"}
	for _, o := range []string{"darwin", "linux", "windows"} {
		for _, a := range []string{"amd64", "arm64"} {
			out = append(out, "workflow-plugin-crm-"+o+"-"+a+".tar.gz")
		}
	}
	return out
}
func assetMap(rows []uploaded) (map[string]uploaded, error) {
	names := expectedNames()
	if len(rows) != len(names) {
		return nil, fail("asset count")
	}
	m := map[string]uploaded{}
	ids := map[int64]bool{}
	var total int64
	for _, a := range rows {
		if !slices.Contains(names, a.Name) || a.Size <= 0 || a.Size > maxAsset || !digestPattern.MatchString(a.Digest) || m[a.Name].Name != "" || a.ID <= 0 || ids[a.ID] || a.State != "uploaded" {
			return nil, fail("asset identity")
		}
		total += a.Size
		ids[a.ID] = true
		m[a.Name] = a
	}
	if total > maxTotal || m["checksums.txt"].Size > 65536 {
		return nil, fail("asset bounds")
	}
	return m, nil
}
func checksumBytes(b []byte, assets map[string]uploaded) error {
	if int64(len(b)) != assets["checksums.txt"].Size || digest(b) != assets["checksums.txt"].Digest {
		return fail("checksum asset")
	}
	if len(b) == 0 || b[len(b)-1] != '\n' {
		return fail("checksum format")
	}
	rows := strings.Split(string(b[:len(b)-1]), "\n")
	if len(rows) != 6 {
		return fail("six checksum records")
	}
	seen := map[string]bool{}
	for _, r := range rows {
		h, n, ok := strings.Cut(r, "  ")
		a, exists := assets[n]
		if !ok || !exists || n == "checksums.txt" || seen[n] || "sha256:"+h != a.Digest {
			return fail("checksum record")
		}
		seen[n] = true
	}
	return nil
}
func receiptZip(s selection, a artifactInfo, b []byte) (receipt, []byte, error) {
	var empty receipt
	if int64(len(b)) != a.Size || digest(b) != a.Digest {
		return empty, nil, fail("artifact bytes")
	}
	z, e := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if e != nil || len(z.File) != 3 {
		return empty, nil, fail("receipt ZIP")
	}
	files := map[string][]byte{}
	for _, f := range z.File {
		if !slices.Contains([]string{"receipt.json", "checksums.txt", "receipt.sha256"}, f.Name) || files[f.Name] != nil || !f.Mode().IsRegular() || f.UncompressedSize64 == 0 || f.UncompressedSize64 > 65536 {
			return empty, nil, fail("receipt ZIP regular members")
		}
		h, e := f.Open()
		if e != nil {
			return empty, nil, fail("receipt member")
		}
		body, e := io.ReadAll(io.LimitReader(h, 65537))
		closeErr := h.Close()
		if e != nil || closeErr != nil || uint64(len(body)) != f.UncompressedSize64 {
			return empty, nil, fail("receipt member bytes")
		}
		files[f.Name] = body
	}
	if string(files["receipt.sha256"]) != strings.TrimPrefix(digest(files["receipt.json"]), "sha256:")+"  receipt.json\n"+strings.TrimPrefix(digest(files["checksums.txt"]), "sha256:")+"  checksums.txt\n" {
		return empty, nil, fail("receipt checksum list")
	}
	// encoding/json accepts a lone case-alias even with DisallowUnknownFields.
	// Receipt authority is canonical; require the exact own key set at both levels.
	var fields map[string]json.RawMessage
	if e := decode(files["receipt.json"], &fields, false); e != nil {
		return empty, nil, e
	}
	keys := []string{"schema", "repository", "tag", "commit", "tree", "workflow_blob", "workflow_ref", "run", "attempt", "draft_id", "assets"}
	if len(fields) != len(keys) {
		return empty, nil, fail("receipt fields")
	}
	for _, key := range keys {
		if _, ok := fields[key]; !ok {
			return empty, nil, fail("receipt field identity")
		}
	}
	var assetFields []map[string]json.RawMessage
	if e := decode(fields["assets"], &assetFields, false); e != nil {
		return empty, nil, e
	}
	for _, row := range assetFields {
		if len(row) != 5 {
			return empty, nil, fail("receipt asset fields")
		}
		for _, key := range []string{"name", "size", "digest", "id", "state"} {
			if _, ok := row[key]; !ok {
				return empty, nil, fail("receipt asset field identity")
			}
		}
	}
	var r receipt
	if e := decode(files["receipt.json"], &r, true); e != nil {
		return empty, nil, e
	}
	if r.Schema != "crm-draft-custody.v2" || r.Repository != repo || r.Tag != s.Tag || r.Commit != s.Commit || r.Tree != s.Tree || r.WorkflowBlob != s.WorkflowBlob || r.WorkflowRef != repo+"/"+workflowPath+"@refs/tags/"+s.Tag || r.Run != s.Run || r.Attempt != 1 || r.DraftID != s.Draft {
		return empty, nil, fail("receipt authority")
	}
	m, e := assetMap(r.Assets)
	if e != nil {
		return empty, nil, e
	}
	if e = checksumBytes(files["checksums.txt"], m); e != nil {
		return empty, nil, e
	}
	return r, files["checksums.txt"], nil
}

type uploaded struct {
	asset
	ID    int64  `json:"id"`
	State string `json:"state"`
}
type releaseInfo struct {
	ID                           int64
	TagName                      string `json:"tag_name"`
	Draft, Prerelease, Immutable *bool
	PublishedAt                  *string `json:"published_at"`
	Assets                       []uploaded
}

func validateRelease(s selection, r receipt, v releaseInfo, published bool) error {
	if v.ID != s.Draft || v.TagName != s.Tag || v.Draft == nil || *v.Draft == published || v.Prerelease == nil || *v.Prerelease {
		return fail("release identity/state")
	}
	if published && (v.Immutable == nil || !*v.Immutable || v.PublishedAt == nil || *v.PublishedAt == "") {
		return fail("published immutability")
	}
	m, e := assetMap(r.Assets)
	if e != nil {
		return e
	}
	if len(v.Assets) != len(m) {
		return fail("uploaded asset count")
	}
	seen := map[int64]bool{}
	for _, a := range v.Assets {
		if a.ID <= 0 || seen[a.ID] || a.State != "uploaded" || m[a.Name] != a {
			return fail("uploaded asset custody")
		}
		seen[a.ID] = true
		delete(m, a.Name)
	}
	return nil
}
func directRelease(t transport, s selection, r receipt, published bool) (releaseInfo, error) {
	var pages [][]releaseInfo
	var empty releaseInfo
	if e := readJSON(t, "releases?per_page=100", &pages); e != nil {
		return empty, e
	}
	if len(pages) == 0 {
		return empty, fail("missing release listing")
	}
	count := 0
	for _, page := range pages {
		if page == nil {
			return empty, fail("invalid release page")
		}
		for _, v := range page {
			if v.ID <= 0 || v.TagName == "" {
				return empty, fail("release listing identity")
			}
			if v.TagName == s.Tag {
				count++
				if e := validateRelease(s, r, v, published); e != nil {
					return empty, e
				}
			}
		}
	}
	if count != 1 {
		return empty, fail("unique release membership")
	}

	var v releaseInfo
	e := readJSON(t, fmt.Sprintf("releases/%d", s.Draft), &v)
	if e != nil {
		return v, e
	}
	return v, validateRelease(s, r, v, published)
}

type binaryCheck func(string, []byte, string) error

func qualifiedBinary(name string, b []byte, commit string) error {
	return checkBinary(name, b, commit, "go1.27.5")
}
func checkBinary(name string, b []byte, commit, compiler string) error {
	platform := strings.TrimSuffix(strings.TrimPrefix(name, "workflow-plugin-crm-"), ".tar.gz")
	osName, arch, ok := strings.Cut(platform, "-")
	if !ok || !slices.Contains([]string{"amd64", "arm64"}, arch) {
		return fail("binary platform")
	}
	r := bytes.NewReader(b)
	switch osName {
	case "linux":
		f, e := elf.NewFile(r)
		if e != nil {
			return fail("ELF format")
		}
		defer f.Close()
		want := elf.EM_X86_64
		if arch == "arm64" {
			want = elf.EM_AARCH64
		}
		if f.Machine != want || f.Class != elf.ELFCLASS64 || f.Entry == 0 || (f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN) {
			return fail("ELF executable architecture")
		}
	case "darwin":
		f, e := macho.NewFile(r)
		if e != nil {
			return fail("Mach-O format")
		}
		defer f.Close()
		want := macho.CpuAmd64
		if arch == "arm64" {
			want = macho.CpuArm64
		}
		if f.Cpu != want || f.Type != macho.TypeExec {
			return fail("Mach-O executable architecture")
		}
	case "windows":
		f, e := pe.NewFile(r)
		if e != nil {
			return fail("PE format")
		}
		defer f.Close()
		want := uint16(pe.IMAGE_FILE_MACHINE_AMD64)
		if arch == "arm64" {
			want = pe.IMAGE_FILE_MACHINE_ARM64
		}
		if _, ok := f.OptionalHeader.(*pe.OptionalHeader64); !ok || f.Machine != want || f.Characteristics&pe.IMAGE_FILE_EXECUTABLE_IMAGE == 0 || f.Characteristics&pe.IMAGE_FILE_DLL != 0 {
			return fail("PE executable architecture")
		}
	default:
		return fail("binary OS")
	}
	info, e := buildinfo.Read(r)
	if e != nil || info.GoVersion != compiler || info.Path != "github.com/GoCodeAlone/workflow-plugin-crm/cmd/workflow-plugin-crm" || info.Main.Path != "github.com/GoCodeAlone/workflow-plugin-crm" {
		return fail("binary Go compiler/package")
	}
	expected := map[string]string{"GOOS": osName, "GOARCH": arch, "vcs": "git", "vcs.revision": commit}
	seen := map[string]bool{}
	modeSeen, modifiedSeen := false, false
	for _, setting := range info.Settings {
		if setting.Key == "-buildmode" {
			if modeSeen || (setting.Value != "exe" && setting.Value != "pie") {
				return fail("binary build mode")
			}
			modeSeen = true
		}
		if setting.Key == "vcs.modified" {
			if modifiedSeen || (setting.Value != "true" && setting.Value != "false") {
				return fail("binary VCS state")
			}
			modifiedSeen = true
		}
		if want, ok := expected[setting.Key]; ok {
			if seen[setting.Key] || setting.Value != want {
				return fail("binary build provenance")
			}
			seen[setting.Key] = true
		}
	}
	if len(seen) != len(expected) || !modeSeen || !modifiedSeen {
		return fail("missing build provenance")
	}
	return nil
}
func checkArchive(name string, b, manifest, contracts, license []byte, tag, commit string, check binaryCheck) error {
	bin := "workflow-plugin-crm"
	if strings.Contains(name, "-windows-") {
		bin += ".exe"
	}
	br := bytes.NewReader(b)
	gz, e := gzip.NewReader(br)
	if e != nil {
		return fail("archive compression")
	}
	defer gz.Close()
	gz.Multistream(false)
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	var total int64
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil || !slices.Contains([]string{bin, "plugin.json", "plugin.contracts.json", "LICENSE"}, h.Name) || seen[h.Name] || h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > 64<<20 {
			return fail("flat archive members")
		}
		seen[h.Name] = true
		total += h.Size
		if total > 64<<20 {
			return fail("archive expanded bound")
		}
		if h.Name == bin {
			data, e := io.ReadAll(tr)
			if e != nil || int64(len(data)) != h.Size {
				return fail("binary bytes")
			}
			if e = check(name, data, commit); e != nil {
				return e
			}
			continue
		}
		if h.Size > maxMeta {
			return fail("archive metadata size")
		}
		data, e := io.ReadAll(tr)
		if e != nil || int64(len(data)) != h.Size {
			return fail("archive metadata")
		}
		switch h.Name {
		case "plugin.contracts.json":
			if !bytes.Equal(data, contracts) {
				return fail("contract source bytes")
			}
		case "LICENSE":
			if !bytes.Equal(data, license) {
				return fail("license source bytes")
			}
		case "plugin.json":
			var m struct{ Name, Version string }
			if e := decode(data, &m, false); e != nil || m.Name != "workflow-plugin-crm" || m.Version != strings.TrimPrefix(tag, "v") || !bytes.Equal(data, manifest) {
				return fail("stamped manifest")
			}
		}
	}
	if len(seen) != 4 {
		return fail("missing archive member")
	}
	tail, e := io.ReadAll(io.LimitReader(gz, 65537))
	if e != nil || len(tail) > 65536 || len(bytes.Trim(tail, "\x00")) != 0 || br.Len() != 0 {
		return fail("archive trailer")
	}
	return nil
}
func verify(t transport, s selection, check binaryCheck) (receipt, error) {
	var r receipt
	if !s.valid() {
		return r, fail("explicit expected authority")
	}
	if e := policy(t); e != nil {
		return r, e
	}
	if e := source(t, s); e != nil {
		return r, e
	}
	var workflow struct {
		ID          int64
		Path, State string
	}
	if e := readJSON(t, fmt.Sprintf("actions/workflows/%d", workflowID), &workflow); e != nil {
		return r, e
	}
	if workflow.ID != workflowID || workflow.Path != workflowPath || workflow.State != "active" {
		return r, fail("workflow identity")
	}
	var run runInfo
	if e := readJSON(t, fmt.Sprintf("actions/runs/%d", s.Run), &run); e != nil {
		return r, e
	}
	if e := validateRun(s, run); e != nil {
		return r, e
	}
	var jobs struct {
		TotalCount int `json:"total_count"`
		Jobs       []jobInfo
	}
	if e := readJSON(t, fmt.Sprintf("actions/runs/%d/jobs?filter=all&per_page=100", s.Run), &jobs); e != nil {
		return r, e
	}
	if jobs.TotalCount != 1 || len(jobs.Jobs) != 1 {
		return r, fail("unique release job")
	}
	if e := validateJob(s, jobs.Jobs[0]); e != nil {
		return r, e
	}
	var arts struct {
		TotalCount int `json:"total_count"`
		Artifacts  []artifactInfo
	}
	if e := readJSON(t, fmt.Sprintf("actions/runs/%d/artifacts?per_page=100", s.Run), &arts); e != nil {
		return r, e
	}
	if arts.TotalCount != 1 || len(arts.Artifacts) != 1 {
		return r, fail("unique receipt artifact")
	}
	a := arts.Artifacts[0]
	if e := validateArtifact(s, a); e != nil {
		return r, e
	}
	var detail artifactInfo
	if e := readJSON(t, fmt.Sprintf("actions/artifacts/%d", s.Artifact), &detail); e != nil {
		return r, e
	}
	if e := validateArtifact(s, detail); e != nil || detail.Digest != a.Digest || detail.Size != a.Size {
		return r, fail("artifact identity drift")
	}
	b, e := t.read(fmt.Sprintf("actions/artifacts/%d/zip", s.Artifact), maxReceipt, true)
	if e != nil {
		return r, e
	}
	r, checks, e := receiptZip(s, a, b)
	if e != nil {
		return r, e
	}
	v, e := directRelease(t, s, r, false)
	if e != nil {
		return r, e
	}
	original, e := sourceFile(t, s, "plugin.json")
	if e != nil {
		return r, e
	}
	manifest := regexp.MustCompile(`(?m)"version": ".*"`).ReplaceAllLiteral(original, []byte(`"version": "`+strings.TrimPrefix(s.Tag, "v")+`"`))
	manifest = regexp.MustCompile(`/releases/download/v[0-9][^/]*/`).ReplaceAllLiteral(manifest, []byte("/releases/download/"+s.Tag+"/"))
	contracts, e := sourceFile(t, s, "plugin.contracts.json")
	if e != nil {
		return r, e
	}
	license, e := sourceFile(t, s, "LICENSE")
	if e != nil {
		return r, e
	}
	for _, a := range v.Assets {
		body, e := t.read(fmt.Sprintf("releases/assets/%d", a.ID), int(a.Size), true)
		if e != nil {
			return r, e
		}
		if int64(len(body)) != a.Size || digest(body) != a.Digest {
			return r, fail("actual draft asset bytes")
		}
		if a.Name == "checksums.txt" {
			if !bytes.Equal(body, checks) {
				return r, fail("actual checksum bytes")
			}
		} else if e = checkArchive(a.Name, body, manifest, contracts, license, s.Tag, s.Commit, check); e != nil {
			return r, e
		}
	}
	if e := source(t, s); e != nil {
		return r, e
	}
	if _, e = directRelease(t, s, r, false); e != nil {
		return r, e
	}
	return r, nil
}
func publishOnce(t transport, s selection, r receipt) error {
	// Exclusive authorized external writer and repository-policy freeze are an
	// operator precondition; there is no atomic GitHub asset CAS. No retry on
	// any ambiguous acknowledgement. Exact ID read immediately precedes PATCH.
	if e := policy(t); e != nil {
		return e
	}
	if e := source(t, s); e != nil {
		return e
	}
	if _, e := directRelease(t, s, r, false); e != nil {
		return e
	}
	if e := t.publish(s.Draft); e != nil {
		return e
	}
	if e := source(t, s); e != nil {
		return e
	}
	if _, e := directRelease(t, s, r, true); e != nil {
		return e
	}
	var tagged releaseInfo
	if e := readJSON(t, "releases/tags/"+s.Tag, &tagged); e != nil {
		return e
	}
	return validateRelease(s, r, tagged, true)
}
func execute(t transport, s selection, publish bool, check binaryCheck) error {
	r, e := verify(t, s, check)
	if e == nil && publish {
		e = publishOnce(t, s, r)
	}
	return e
}
func trustedGH(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fail("explicit absolute gh executable required")
	}
	resolved, e := filepath.EvalSymlinks(path)
	if e != nil {
		return "", fail("gh executable identity")
	}
	info, e := os.Lstat(resolved)
	if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 || info.Mode().Perm()&0022 != 0 {
		return "", fail("trusted gh executable")
	}
	return resolved, nil
}
func main() {
	var s selection
	var publish, exclusive bool
	var confirm, ghPath string
	flag.StringVar(&ghPath, "gh", "", "explicit approved absolute path of existing authorized gh executable")
	flag.StringVar(&s.Tag, "tag", "", "approved exact stable tag")
	flag.StringVar(&s.Commit, "commit", "", "approved signed commit")
	flag.StringVar(&s.Tree, "tree", "", "approved Git tree")
	flag.StringVar(&s.WorkflowBlob, "workflow-blob", "", "approved release workflow Git blob")
	flag.Int64Var(&s.Run, "run", 0, "approved exact run ID")
	flag.Int64Var(&s.Job, "job", 0, "approved exact release job ID")
	flag.Int64Var(&s.Artifact, "artifact", 0, "approved exact artifact ID")
	flag.Int64Var(&s.Draft, "draft", 0, "approved exact draft ID")
	flag.BoolVar(&publish, "publish", false, "explicitly approved publication, never default")
	flag.BoolVar(&exclusive, "exclusive-writer", false, "operator confirms policy/external-writer freeze")
	flag.StringVar(&confirm, "confirm", "", "exact tag:draft ID for approved publication")
	flag.Parse()
	if !s.valid() || flag.NArg() != 0 || (publish && (!exclusive || confirm != fmt.Sprintf("%s:%d", s.Tag, s.Draft))) || (!publish && (exclusive || confirm != "")) {
		fmt.Fprintln(os.Stderr, "custody refused: explicit expected authority or approval")
		os.Exit(1)
	}
	gh, e := trustedGH(ghPath)
	if e != nil {
		fmt.Fprintln(os.Stderr, "custody refused: authorized gh unavailable")
		os.Exit(1)
	}
	t := ghTransport{exe: gh}
	e = execute(t, s, publish, qualifiedBinary)
	if e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
	if publish {
		fmt.Printf("Verified immutable published release %s ID %d; no registry notification\n", s.Tag, s.Draft)
	} else {
		fmt.Printf("Verified exact draft %s ID %d; no publication performed\n", s.Tag, s.Draft)
	}
}
