package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func boolp(x bool) *bool { return &x }
func expected() selection {
	return selection{Tag: "v0.1.5", Commit: strings.Repeat("a", 40), Tree: strings.Repeat("b", 40), WorkflowBlob: gitBlob([]byte("fixture workflow")), Run: 101, Job: 102, Artifact: 103, Draft: 104}
}
func fixture() (receipt, []byte) {
	s := expected()
	r := receipt{Schema: "crm-draft-custody.v2", Repository: repo, Tag: s.Tag, Commit: s.Commit, Tree: s.Tree, WorkflowBlob: s.WorkflowBlob, WorkflowRef: repo + "/" + workflowPath + "@refs/tags/" + s.Tag, Run: s.Run, Attempt: 1, DraftID: s.Draft}
	var checks strings.Builder
	for i, n := range expectedNames()[1:] {
		b := []byte("fixture " + n)
		h := digest(b)
		r.Assets = append(r.Assets, uploaded{asset: asset{n, int64(len(b)), h}, ID: int64(10 + i), State: "uploaded"})
		fmt.Fprintf(&checks, "%s  %s\n", strings.TrimPrefix(h, "sha256:"), n)
	}
	b := []byte(checks.String())
	r.Assets = append(r.Assets, uploaded{asset: asset{"checksums.txt", int64(len(b)), digest(b)}, ID: 16, State: "uploaded"})
	return r, b
}
func TestStrictJSON(t *testing.T) {
	for _, s := range []string{`{"x":1,"x":2}`, `{"x":{"ID":1,"id":2}}`, `{"x":1}{}`, `{"x":[{"a":1,"a":2}]}`} {
		var v any
		if decode([]byte(s), &v, false) == nil {
			t.Fatal("accepted duplicate/extra JSON")
		}
	}
	var v any
	if e := decode([]byte(`{"x":[{"ID":1},{"id":2}]}`), &v, false); e != nil {
		t.Fatal(e)
	}
}
func TestExactRunAndJob(t *testing.T) {
	s := expected()
	v := runInfo{ID: s.Run, WorkflowID: workflowID, RunAttempt: 1, Event: "push", Path: workflowPath, Status: "completed", Conclusion: "success", HeadBranch: s.Tag, HeadSHA: s.Commit, Repository: repoIdentity{repoID, repo}, HeadRepository: repoIdentity{repoID, repo}}
	if e := validateRun(s, v); e != nil {
		t.Fatal(e)
	}
	for _, mode := range []string{"workflow", "path", "event", "tag", "head", "attempt", "run", "repo", "head-repo", "conclusion"} {
		t.Run(mode, func(t *testing.T) {
			x := v
			switch mode {
			case "workflow":
				x.WorkflowID++
			case "path":
				x.Path = "other"
			case "event":
				x.Event = "workflow_dispatch"
			case "tag":
				x.HeadBranch = "main"
			case "head":
				x.HeadSHA = strings.Repeat("f", 40)
			case "attempt":
				x.RunAttempt++
			case "run":
				x.ID++
			case "repo":
				x.Repository.ID++
			case "head-repo":
				x.HeadRepository.ID++
			case "conclusion":
				x.Conclusion = "failure"
			}
			if validateRun(s, x) == nil {
				t.Fatal("spoofed run accepted")
			}
		})
	}
	j := jobInfo{ID: s.Job, RunID: s.Run, RunAttempt: 1, HeadSHA: s.Commit, Name: "release", Status: "completed", Conclusion: "success"}
	for _, n := range requiredSteps {
		j.Steps = append(j.Steps, struct{ Name, Status, Conclusion string }{n, "completed", "success"})
	}
	if e := validateJob(s, j); e != nil {
		t.Fatal(e)
	}
	for _, mode := range []string{"missing", "skipped", "duplicate", "reordered", "head", "attempt", "job"} {
		t.Run(mode, func(t *testing.T) {
			x := j
			x.Steps = append(x.Steps[:0:0], j.Steps...)
			switch mode {
			case "missing":
				x.Steps = x.Steps[:len(x.Steps)-1]
			case "skipped":
				x.Steps[7].Conclusion = "skipped"
			case "duplicate":
				x.Steps = append(x.Steps, x.Steps[0])
			case "reordered":
				x.Steps[6], x.Steps[7] = x.Steps[7], x.Steps[6]
			case "head":
				x.HeadSHA = "other"
			case "attempt":
				x.RunAttempt++
			case "job":
				x.ID++
			}
			if validateJob(s, x) == nil {
				t.Fatal("spoofed mandatory step/job accepted")
			}
		})
	}
}
func zipFixture(t *testing.T, mode string) (artifactInfo, []byte) {
	t.Helper()
	r, checks := fixture()
	return zipWithReceipt(t, r, checks, mode)
}
func zipWithReceipt(t *testing.T, r receipt, checks []byte, mode string) (artifactInfo, []byte) {
	t.Helper()
	s := expected()
	raw, _ := json.Marshal(r)
	switch mode {
	case "wrong-workflow":
		r.WorkflowBlob = strings.Repeat("f", 40)
		raw, _ = json.Marshal(r)
	case "wrong-run":
		r.Run++
		raw, _ = json.Marshal(r)
	case "duplicate-json":
		raw = append([]byte(`{"schema":"crm-draft-custody.v2",`), raw[1:]...)
	case "case-alias":
		raw = bytes.Replace(raw, []byte(`"schema"`), []byte(`"SCHEMA"`), 1)
	case "asset-alias":
		raw = bytes.Replace(raw, []byte(`"name"`), []byte(`"NAME"`), 1)
	case "checksum-drift":
		checks = append(checks, []byte("x\n")...)
	}
	manifest := []byte(strings.TrimPrefix(digest(raw), "sha256:") + "  receipt.json\n" + strings.TrimPrefix(digest(checks), "sha256:") + "  checksums.txt\n")
	if mode == "receipt-hash-drift" {
		manifest[0] = 'x'
	}
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	write := func(name string, b []byte, mode os.FileMode) {
		t.Helper()
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		h.SetMode(mode)
		f, e := z.CreateHeader(h)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = f.Write(b); e != nil {
			t.Fatal(e)
		}
	}
	name := "receipt.json"
	if mode == "unsafe-path" {
		name = "../receipt.json"
	}
	m := os.FileMode(0600)
	if mode == "symlink" {
		m |= os.ModeSymlink
	}
	write(name, raw, m)
	write("checksums.txt", checks, 0600)
	write("receipt.sha256", manifest, 0600)
	if mode == "duplicate-member" {
		write("receipt.json", raw, 0600)
	}
	if e := z.Close(); e != nil {
		t.Fatal(e)
	}
	body := buf.Bytes()
	a := artifactInfo{ID: s.Artifact, Name: "crm-draft-receipt-101-1", Digest: digest(body), Size: int64(len(body)), Expired: boolp(false), ExpiresAt: time.Now().Add(time.Hour)}
	a.WorkflowRun.ID = s.Run
	a.WorkflowRun.RepositoryID = repoID
	a.WorkflowRun.HeadRepositoryID = repoID
	a.WorkflowRun.HeadSHA = s.Commit
	a.WorkflowRun.HeadBranch = s.Tag
	return a, body
}
func TestReceiptZIPAndArtifact(t *testing.T) {
	s := expected()
	a, b := zipFixture(t, "exact")
	if e := validateArtifact(s, a); e != nil {
		t.Fatal(e)
	}
	if _, _, e := receiptZip(s, a, b); e != nil {
		t.Fatal(e)
	}
	for _, mode := range []string{"wrong-workflow", "wrong-run", "duplicate-json", "case-alias", "asset-alias", "checksum-drift", "receipt-hash-drift", "unsafe-path", "symlink", "duplicate-member"} {
		t.Run(mode, func(t *testing.T) {
			a, b := zipFixture(t, mode)
			if _, _, e := receiptZip(s, a, b); e == nil {
				t.Fatal("invalid receipt accepted")
			}
		})
	}
	for _, mode := range []string{"id", "run", "ref", "head", "digest", "name", "expiry", "expired", "size"} {
		t.Run(mode, func(t *testing.T) {
			x := a
			switch mode {
			case "id":
				x.ID++
			case "run":
				x.WorkflowRun.ID++
			case "ref":
				x.WorkflowRun.HeadBranch = "main"
			case "head":
				x.WorkflowRun.HeadSHA = "other"
			case "digest":
				x.Digest = "garbage"
			case "name":
				x.Name = "other"
			case "expiry":
				x.ExpiresAt = time.Now().Add(-time.Hour)
			case "expired":
				x.Expired = boolp(true)
			case "size":
				x.Size = maxReceipt + 1
			}
			if validateArtifact(s, x) == nil {
				t.Fatal("artifact spoof accepted")
			}
		})
	}
	x := a
	x.Digest = "sha256:" + strings.Repeat("0", 64)
	if _, _, e := receiptZip(s, x, b); e == nil {
		t.Fatal("artifact digest mismatch accepted")
	}
}
func releaseFixture(published bool) releaseInfo {
	s := expected()
	r, _ := fixture()
	v := releaseInfo{ID: s.Draft, TagName: s.Tag, Draft: boolp(!published), Prerelease: boolp(false), Immutable: boolp(published)}
	if published {
		p := "2026-12-27T00:00:00Z"
		v.PublishedAt = &p
	}
	v.Assets = append([]uploaded(nil), r.Assets...)
	return v
}
func TestExactReleaseCustody(t *testing.T) {
	s := expected()
	r, _ := fixture()
	v := releaseFixture(false)
	if e := validateRelease(s, r, v, false); e != nil {
		t.Fatal(e)
	}
	if e := validateRelease(s, r, releaseFixture(true), true); e != nil {
		t.Fatal(e)
	}
	for _, mode := range []string{"id", "tag", "digest", "size", "state", "asset-id", "missing", "duplicate", "draft", "prerelease"} {
		t.Run(mode, func(t *testing.T) {
			x := releaseFixture(false)
			switch mode {
			case "id":
				x.ID++
			case "tag":
				x.TagName = "v0.1.6"
			case "digest":
				x.Assets[0].Digest = "sha256:" + strings.Repeat("c", 64)
			case "size":
				x.Assets[0].Size++
			case "state":
				x.Assets[0].State = "new"
			case "asset-id":
				x.Assets[0].ID += 100
			case "missing":
				x.Assets = x.Assets[1:]
			case "duplicate":
				x.Assets[1] = x.Assets[0]
			case "draft":
				x.Draft = boolp(false)
			case "prerelease":
				x.Prerelease = boolp(true)
			}
			if validateRelease(s, r, x, false) == nil {
				t.Fatal("draft drift accepted")
			}
		})
	}
	x := releaseFixture(true)
	x.Immutable = boolp(false)
	if validateRelease(s, r, x, true) == nil {
		t.Fatal("mutable published release accepted")
	}
}

type fakePublisher struct {
	mode     string
	calls    []string
	patches  int
	reads    int
	full     bool
	artifact artifactInfo
	zip      []byte
	r        receipt
	bodies   map[int64][]byte
}

func (f *fakePublisher) read(path string, _ int, _ bool) ([]byte, error) {
	f.calls = append(f.calls, path)
	if f.mode == "denied" {
		return nil, fail("denied")
	}
	s := expected()
	var v any
	if f.full {
		if body, ok := f.fullRead(path); ok {
			return body, nil
		}
	}
	switch path {
	case "immutable-releases":
		v = map[string]any{"enabled": f.mode != "policy-disabled"}
	case "git/ref/heads/main":
		v = gitRef{Ref: "refs/heads/main", Object: gitObject{"commit", s.Commit}}
	case "git/ref/tags/" + s.Tag:
		v = gitRef{Ref: "refs/tags/" + s.Tag, Object: gitObject{"commit", s.Commit}}
	case "git/commits/" + s.Commit:
		c := commitInfo{SHA: s.Commit}
		c.Tree.SHA = s.Tree
		c.Verification.Verified = boolp(f.mode != "unsigned")
		v = c
	case "git/trees/" + s.Tree + "?recursive=1":
		entries := []map[string]string{}
		for path, body := range fakeSource {
			mode := "100644"
			if f.mode == "symlink-source" && path == "plugin.json" {
				mode = "120000"
			}
			entries = append(entries, map[string]string{"path": path, "mode": mode, "type": "blob", "sha": gitBlob(body)})
		}
		v = map[string]any{"sha": s.Tree, "truncated": false, "tree": entries}
	case "contents/" + workflowPath + "?ref=" + s.Commit, "contents/plugin.json?ref=" + s.Commit, "contents/plugin.contracts.json?ref=" + s.Commit, "contents/LICENSE?ref=" + s.Commit:
		file := strings.TrimSuffix(strings.TrimPrefix(path, "contents/"), "?ref="+s.Commit)
		b := fakeSource[file]
		v = contentInfo{SHA: gitBlob(b), Encoding: "base64", Content: base64.StdEncoding.EncodeToString(b), Size: int64(len(b)), Type: "file", Path: file}
	case "releases?per_page=100":
		x := f.release()
		if f.mode == "duplicate-release" {
			v = [][]releaseInfo{{x, x}}
		} else {
			v = [][]releaseInfo{{x}}
		}
	case "releases/tags/" + s.Tag:
		v = f.release()
	case fmt.Sprintf("releases/%d", s.Draft):
		f.reads++
		x := f.release()
		if f.mode == "replaced-asset-id" && f.reads > 1 && f.patches == 0 {
			x.Assets[0].ID += 1000
		}
		v = x
	default:
		return nil, fail("unknown fake path")
	}
	return json.Marshal(v)
}
func (f *fakePublisher) publish(id int64) error {
	if id != expected().Draft {
		return fail("wrong fake ID")
	}
	f.patches++
	f.calls = append(f.calls, "PATCH")
	if f.mode == "unknown-ack" {
		return fail("unknown ack")
	}
	return nil
}
func TestPublishOneOnlyAfterFreshChecks(t *testing.T) {
	s := expected()
	r, _ := fixture()
	for _, mode := range []string{"exact", "policy-disabled", "unsigned", "draft-drift", "unknown-ack", "post-mutable"} {
		t.Run(mode, func(t *testing.T) {
			f := &fakePublisher{mode: mode}
			e := publishOnce(f, s, r)
			if (e == nil) != (mode == "exact") {
				t.Fatalf("unexpected result %v", e)
			}
			want := 0
			if mode == "exact" || mode == "unknown-ack" || mode == "post-mutable" {
				want = 1
			}
			if f.patches != want {
				t.Fatal("unsafe patch count")
			}
			for i, x := range f.calls {
				if x == "PATCH" && (i == 0 || f.calls[i-1] != fmt.Sprintf("releases/%d", s.Draft)) {
					t.Fatal("missing immediate last direct ID read")
				}
			}
		})
	}
}
func TestFlatArchive(t *testing.T) {
	manifest := []byte(`{"name":"workflow-plugin-crm","version":"0.1.5"}`)
	contracts := []byte("contract")
	license := []byte("license")
	for _, mode := range []string{"exact", "windows", "wrong-contract", "wrong-license", "wrong-manifest", "duplicate", "symlink", "extra"} {
		t.Run(mode, func(t *testing.T) {
			var b bytes.Buffer
			gz := gzip.NewWriter(&b)
			tw := tar.NewWriter(gz)
			bin := "workflow-plugin-crm"
			name := "workflow-plugin-crm-linux-amd64.tar.gz"
			if mode == "windows" {
				bin += ".exe"
				name = "workflow-plugin-crm-windows-amd64.tar.gz"
			}
			write := func(n string, data []byte, kind byte) {
				h := &tar.Header{Name: n, Mode: 0600, Typeflag: kind, Size: int64(len(data))}
				if kind == tar.TypeSymlink {
					h.Size = 0
					h.Linkname = bin
				}
				if e := tw.WriteHeader(h); e != nil {
					t.Fatal(e)
				}
				if kind == tar.TypeReg {
					if _, e := tw.Write(data); e != nil {
						t.Fatal(e)
					}
				}
			}
			write(bin, []byte("inert binary"), tar.TypeReg)
			m, c, l := manifest, contracts, license
			if mode == "wrong-manifest" {
				m = []byte("other")
			}
			if mode == "wrong-contract" {
				c = []byte("other")
			}
			if mode == "wrong-license" {
				l = []byte("other")
			}
			if mode == "symlink" {
				write("plugin.json", nil, tar.TypeSymlink)
			} else {
				write("plugin.json", m, tar.TypeReg)
			}
			write("plugin.contracts.json", c, tar.TypeReg)
			write("LICENSE", l, tar.TypeReg)
			if mode == "duplicate" {
				write(bin, []byte("duplicate"), tar.TypeReg)
			}
			if mode == "extra" {
				write("extra", []byte("extra"), tar.TypeReg)
			}
			if e := tw.Close(); e != nil {
				t.Fatal(e)
			}
			if e := gz.Close(); e != nil {
				t.Fatal(e)
			}
			e := checkArchive(name, b.Bytes(), manifest, contracts, license, "v0.1.5", expected().Commit, syntheticBinary)
			if (e == nil) != (mode == "exact" || mode == "windows") {
				t.Fatalf("archive validation %v", e)
			}
		})
	}
}

var fakeSource = map[string][]byte{
	workflowPath:            []byte("fixture workflow"),
	"plugin.json":           []byte(`{"name": "workflow-plugin-crm", "version": "0.1.4"}`),
	"plugin.contracts.json": []byte("contract"),
	"LICENSE":               []byte("license"),
}

func syntheticBinary(_ string, data []byte, _ string) error {
	if !bytes.Equal(data, []byte("inert binary")) {
		return fail("fixture binary")
	}
	return nil
}
func (f *fakePublisher) release() releaseInfo {
	x := releaseFixture(f.patches > 0)
	if f.full {
		x.Assets = append([]uploaded(nil), f.r.Assets...)
	}
	if f.mode == "draft-drift" && f.patches == 0 {
		x.Assets[0].Size++
	}
	if f.mode == "post-mutable" && f.patches > 0 {
		x.Immutable = boolp(false)
	}
	return x
}
func archiveFixture(t *testing.T, name string) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	bin := "workflow-plugin-crm"
	if strings.Contains(name, "-windows-") {
		bin += ".exe"
	}
	for _, entry := range []struct {
		name string
		data []byte
	}{{bin, []byte("inert binary")}, {"plugin.json", []byte(`{"name": "workflow-plugin-crm", "version": "0.1.5"}`)}, {"plugin.contracts.json", fakeSource["plugin.contracts.json"]}, {"LICENSE", fakeSource["LICENSE"]}} {
		if e := tw.WriteHeader(&tar.Header{Name: entry.name, Mode: 0600, Typeflag: tar.TypeReg, Size: int64(len(entry.data))}); e != nil {
			t.Fatal(e)
		}
		if _, e := tw.Write(entry.data); e != nil {
			t.Fatal(e)
		}
	}
	if e := tw.Close(); e != nil {
		t.Fatal(e)
	}
	if e := gz.Close(); e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}
func fullFixture(t *testing.T, mode string) *fakePublisher {
	t.Helper()
	r, _ := fixture()
	r.Assets = nil
	f := &fakePublisher{mode: mode, full: true, bodies: map[int64][]byte{}}
	var checks strings.Builder
	for i, name := range expectedNames()[1:] {
		data := archiveFixture(t, name)
		id := int64(10 + i)
		f.bodies[id] = data
		r.Assets = append(r.Assets, uploaded{asset: asset{name, int64(len(data)), digest(data)}, ID: id, State: "uploaded"})
		fmt.Fprintf(&checks, "%s  %s\n", strings.TrimPrefix(digest(data), "sha256:"), name)
	}
	b := []byte(checks.String())
	f.bodies[16] = b
	r.Assets = append(r.Assets, uploaded{asset: asset{"checksums.txt", int64(len(b)), digest(b)}, ID: 16, State: "uploaded"})
	f.r = r
	f.artifact, f.zip = zipWithReceipt(t, r, b, "exact")
	return f
}
func (f *fakePublisher) fullRead(path string) ([]byte, bool) {
	s := expected()
	var v any
	switch path {
	case fmt.Sprintf("actions/workflows/%d", workflowID):
		v = map[string]any{"id": workflowID, "path": workflowPath, "state": "active"}
	case fmt.Sprintf("actions/runs/%d", s.Run):
		r := runInfo{ID: s.Run, WorkflowID: workflowID, RunAttempt: 1, Event: "push", Path: workflowPath, Status: "completed", Conclusion: "success", HeadBranch: s.Tag, HeadSHA: s.Commit, Repository: repoIdentity{repoID, repo}, HeadRepository: repoIdentity{repoID, repo}}
		switch f.mode {
		case "wrong-workflow":
			r.WorkflowID++
		case "wrong-ref":
			r.HeadBranch = "main"
		case "wrong-attempt":
			r.RunAttempt++
		}
		v = r
	case fmt.Sprintf("actions/runs/%d/jobs?filter=all&per_page=100", s.Run):
		j := jobInfo{ID: s.Job, RunID: s.Run, RunAttempt: 1, HeadSHA: s.Commit, Name: "release", Status: "completed", Conclusion: "success"}
		for _, n := range requiredSteps {
			j.Steps = append(j.Steps, struct{ Name, Status, Conclusion string }{n, "completed", "success"})
		}
		if f.mode == "missing-step" {
			j.Steps = j.Steps[:len(j.Steps)-1]
		}
		if f.mode == "skipped-step" {
			j.Steps[0].Conclusion = "skipped"
		}
		v = map[string]any{"total_count": 1, "jobs": []jobInfo{j}}
	case fmt.Sprintf("actions/runs/%d/artifacts?per_page=100", s.Run):
		arts := []artifactInfo{f.artifact}
		if f.mode == "duplicate-artifact" {
			arts = append(arts, f.artifact)
		}
		v = map[string]any{"total_count": len(arts), "artifacts": arts}
	case fmt.Sprintf("actions/artifacts/%d", s.Artifact):
		v = f.artifact
	case fmt.Sprintf("actions/artifacts/%d/zip", s.Artifact):
		return f.zip, true
	default:
		for id, b := range f.bodies {
			if path == fmt.Sprintf("releases/assets/%d", id) {
				return b, true
			}
		}
		return nil, false
	}
	b, _ := json.Marshal(v)
	return b, true
}
func TestCoordinatorEntrypointFullFakeTransport(t *testing.T) {
	for _, mode := range []string{"publish", "verify-only", "wrong-workflow", "wrong-ref", "wrong-attempt", "missing-step", "skipped-step", "duplicate-artifact", "duplicate-release", "symlink-source", "replaced-asset-id", "denied", "unknown-ack", "post-mutable"} {
		t.Run(mode, func(t *testing.T) {
			f := fullFixture(t, mode)
			err := execute(f, expected(), mode != "verify-only", syntheticBinary)
			good := mode == "publish" || mode == "verify-only"
			if (err == nil) != good {
				t.Fatalf("unexpected result %v", err)
			}
			want := 0
			if mode == "publish" || mode == "unknown-ack" || mode == "post-mutable" {
				want = 1
			}
			if f.patches != want {
				t.Fatalf("unsafe patch count %d, want %d", f.patches, want)
			}
		})
	}
}
func TestQualifiedBinaryRefusesNonExecutables(t *testing.T) {
	for _, name := range expectedNames()[1:] {
		if qualifiedBinary(name, []byte("inert binary"), expected().Commit) == nil {
			t.Fatal("accepted arbitrary binary")
		}
	}
}

// The full fake transport uses inert payloads to isolate the authority flow.
// Independently build one real tiny, local-only native executable with exact
// package/module and Git provenance; every actual release archive is checked
// by the pinned production wrapper, not by the injected fixture validator.
func TestQualifiedBinaryRealNativeFixture(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(t.TempDir(), "fixture")
	if runtime.GOOS == "windows" {
		out += ".exe"
	}
	if !strings.Contains(" linux darwin windows ", " "+runtime.GOOS+" ") || !strings.Contains(" amd64 arm64 ", " "+runtime.GOARCH+" ") {
		t.Fatal("unsupported native fixture platform")
	}
	git, e := exec.LookPath("git")
	if e != nil {
		t.Fatal(e)
	}
	cache := os.Getenv("GOCACHE")
	if cache == "" {
		c, e := os.UserCacheDir()
		if e != nil {
			t.Fatal(e)
		}
		cache = filepath.Join(c, "go-build")
	}
	if !filepath.IsAbs(cache) {
		t.Fatal("invalid local build cache")
	}
	goexe := filepath.Join(runtime.GOROOT(), "bin", "go")
	if runtime.GOOS == "windows" {
		goexe += ".exe"
	}
	write := func(name, body string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(path, []byte(body), 0600); e != nil {
			t.Fatal(e)
		}
	}
	write("go.mod", "module github.com/GoCodeAlone/workflow-plugin-crm\n\ngo 1.26.4\n")
	write("cmd/workflow-plugin-crm/main.go", "package main\nfunc main() {}\n")
	run := func(exe string, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Dir = dir
		env := []string{}
		for _, entry := range os.Environ() {
			k, _, _ := strings.Cut(entry, "=")
			if strings.HasPrefix(k, "GIT_") || strings.HasPrefix(k, "GO") || k == "CGO_ENABLED" || k == "HOME" {
				continue
			}
			env = append(env, entry)
		}
		cmd.Env = append(env, "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOWORK=off", "GOENV=off", "GOFLAGS=", "CGO_ENABLED=0", "GOCACHE="+cache)
		// The ambient PATH/GOROOT tools are only the normal local compiler and Git,
		// never gh; no module dependencies, credentials or remote.
		b, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("native fixture setup: %v", e)
		}
		return strings.TrimSpace(string(b))
	}
	run(git, "init", "-q")
	run(git, "add", ".")
	run(git, "-c", "commit.gpgSign=false", "commit", "-qm", "fixture")
	commit := run(git, "rev-parse", "HEAD")
	run(goexe, "build", "-buildvcs=true", "-o", out, "./cmd/workflow-plugin-crm")
	b, e := os.ReadFile(out)
	if e != nil {
		t.Fatal(e)
	}
	name := "workflow-plugin-crm-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
	if e = checkBinary(name, b, commit, runtime.Version()); e != nil {
		t.Fatal(e)
	}
	if checkBinary(name, b, strings.Repeat("f", 40), runtime.Version()) == nil {
		t.Fatal("wrong revision")
	}
	if checkBinary(name, b, commit, "go0.0.0") == nil {
		t.Fatal("wrong compiler")
	}
	wrong := "arm64"
	if runtime.GOARCH == "arm64" {
		wrong = "amd64"
	}
	if checkBinary("workflow-plugin-crm-"+runtime.GOOS+"-"+wrong+".tar.gz", b, commit, runtime.Version()) == nil {
		t.Fatal("wrong architecture")
	}
	if runtime.Version() == "go1.27.5" {
		if e = qualifiedBinary(name, b, commit); e != nil {
			t.Fatal(e)
		}
	} else if qualifiedBinary(name, b, commit) == nil {
		t.Fatal("unpinned production compiler accepted")
	}
}
func TestGHExactHostAndArgumentCustody(t *testing.T) {
	if runtime.GOOS == "windows" {
		return
	} // Runs on the ordinary Linux release coordinator lane.
	dir := t.TempDir()
	path := filepath.Join(dir, "gh")
	capture := filepath.Join(dir, "argv")
	t.Setenv("GH_ARGV_CAPTURE", capture)
	if e := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$GH_ARGV_CAPTURE\"\nif [ \"${GH_FORCE_FAILURE:-0}\" = 1 ]; then exit 22; fi\nprintf '%s\\n' \"$@\"\n"), 0700); e != nil {
		t.Fatal(e)
	}
	resolved, e := trustedGH(path)
	if e != nil {
		t.Fatal(e)
	}
	t.Setenv("GH_HOST", "example.invalid")
	gh := ghTransport{exe: resolved}
	b, e := gh.read("releases?per_page=100", maxMeta, false)
	want := "api\n--hostname\ngithub.com\n--method\nGET\n-H\nX-GitHub-Api-Version: 2026-03-10\n--paginate\n--slurp\n" + apiRoot + "releases?per_page=100\n"
	if e != nil || string(b) != want {
		t.Fatalf("wrong GET argv: %v", e)
	}
	// Actual GitHub Actions ZIP endpoints reject octet-stream (HTTP 415);
	// release asset downloads require it. Preserve exact GET argv by class.
	for _, row := range []struct{ path, want string }{
		{"actions/artifacts/103/zip", "api\n--hostname\ngithub.com\n--method\nGET\n-H\nX-GitHub-Api-Version: 2026-03-10\n" + apiRoot + "actions/artifacts/103/zip\n"},
		{"releases/assets/123", "api\n--hostname\ngithub.com\n--method\nGET\n-H\nX-GitHub-Api-Version: 2026-03-10\n-H\nAccept: application/octet-stream\n" + apiRoot + "releases/assets/123\n"},
	} {
		b, e = gh.read(row.path, maxMeta, true)
		if e != nil || string(b) != row.want {
			t.Fatalf("wrong binary GET argv: %v", e)
		}
		t.Setenv("GH_FORCE_FAILURE", "1")
		if b, e = gh.read(row.path, maxMeta, true); e == nil || len(b) != 0 {
			t.Fatal("binary endpoint failure accepted")
		}
		t.Setenv("GH_FORCE_FAILURE", "0")
		got, e := os.ReadFile(capture)
		if e != nil || string(got) != row.want {
			t.Fatal("binary endpoint failure changed argv")
		}
	}
	if _, e = gh.read("other/123", maxMeta, true); e == nil {
		t.Fatal("unknown binary endpoint accepted")
	}
	// Capture PATCH argv by invoking exactly the same fake executable; it never
	// performs a request. The command's output is discarded by publish().
	if e = gh.publish(123); e != nil {
		t.Fatal(e)
	}
	b, e = os.ReadFile(capture)
	if e != nil || string(b) != "api\n--hostname\ngithub.com\n--method\nPATCH\n-H\nX-GitHub-Api-Version: 2026-03-10\n-F\ndraft=false\n"+apiRoot+"releases/123\n" {
		t.Fatal("wrong PATCH argv")
	}
	if _, e = trustedGH("gh"); e == nil {
		t.Fatal("ambient path accepted")
	}
	if e = os.Chmod(path, 0777); e != nil {
		t.Fatal(e)
	}
	if _, e = trustedGH(path); e == nil {
		t.Fatal("writable executable accepted")
	}
}
