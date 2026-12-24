package node_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/eventloop"
	"github.com/MoeForge/moejs/node"
	"github.com/stretchr/testify/require"
)

// The differential test runs the cases of testdata/fsprobe.mjs in moejs
// and compares their results with Node.js 24's, in testdata/fs_node.json
// (testdata/fsgen.mjs writes it), over trees built from
// testdata/fstree.json. The fields that depend on the tree's instance
// (device, inode, times, owner, blocks) or on its file system (a
// directory's nlink and size) are compared only with MOEJS_NODE set to a
// node binary: the test then runs the read cases in Node.js over the very
// tree moejs read too.

type treeSpec struct {
	Dirs  []string          `json:"dirs"`
	Files map[string]string `json:"files"`
	Links map[string]string `json:"links"`
	Modes map[string]int    `json:"modes"`
}

var hexEscape = regexp.MustCompile(`\\x([0-9a-f]{2})`)

func makeSpecTree(t *testing.T, dir string) {
	t.Helper()
	raw, err := os.ReadFile("testdata/fstree.json")
	require.NoError(t, err)
	var spec treeSpec
	require.NoError(t, json.Unmarshal(raw, &spec))
	for _, d := range spec.Dirs {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, d), 0o775))
	}
	for name, content := range spec.Files {
		data := []byte(content)
		if strings.Contains(content, `\x`) {
			data = []byte(hexEscape.ReplaceAllStringFunc(content, func(m string) string {
				n, _ := strconv.ParseUint(m[2:], 16, 8)
				return string([]byte{byte(n)})
			}))
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0o664))
	}
	for name, target := range spec.Links {
		require.NoError(t, os.Symlink(target, filepath.Join(dir, name)))
	}
	for name, mode := range spec.Modes {
		require.NoError(t, os.Chmod(filepath.Join(dir, name), os.FileMode(mode)))
	}
}

// runProbe runs probeRead or probeWrite of fsprobe.mjs in moejs over dir,
// through a module that imports node:fs statically.
func runProbe(t *testing.T, which, dir string, write bool) map[string]any {
	t.Helper()
	src, err := os.ReadFile("testdata/fsprobe.mjs")
	require.NoError(t, err)
	probe, err := moejs.Compile("fsprobe.mjs", string(src))
	require.NoError(t, err)
	main, err := moejs.Compile("main.mjs", `import fs from "node:fs";
import { Buffer } from "node:buffer";
import { probeRead, probeWrite } from "./fsprobe.mjs";
export async function main(which, root) {
	const probe = which === "read" ? probeRead : probeWrite;
	return JSON.stringify(await probe(fs, fs.promises, Buffer, root));
}`)
	require.NoError(t, err)
	resolve := node.Resolver(func(_ moejs.Referrer, spec string) (*moejs.Module, error) {
		if spec == "./fsprobe.mjs" {
			return probe, nil
		}
		return nil, os.ErrNotExist
	})
	linked, err := moejs.Link(main, resolve)
	require.NoError(t, err)
	rt := moejs.NewRuntime(moejs.Options{})
	loop, err := eventloop.New(rt, eventloop.Options{})
	require.NoError(t, err)
	api, err := node.InstallLoop(loop, node.Options{FS: &node.FSOptions{Root: dir, Write: write}})
	require.NoError(t, err)
	defer api.Close()
	hook, err := linked.Hook("main")
	require.NoError(t, err)
	var p moejs.Value
	require.NoError(t, loop.Run(func(rt *moejs.Runtime) error {
		if err := rt.Load(linked); err != nil {
			return err
		}
		var err error
		p, err = rt.Call(hook, moejs.String(which), moejs.String(dir))
		return err
	}))
	state, res, ok := moejs.PromiseResult(p)
	require.True(t, ok)
	require.Equal(t, moejs.PromiseFulfilled, state, "the probe failed: %s", res.String())
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.String()), &out))
	return out
}

// volatile are the Stats fields that differ between two trees built
// alike. birthtimeMs differs from Node's statx birth time on Linux, where
// moejs gives ctimeMs, as libuv does without statx.
var volatile = map[string]bool{
	"dev": true, "ino": true, "atimeMs": true, "mtimeMs": true, "ctimeMs": true, "birthtimeMs": true,
	"mtime": true, "uid": true, "gid": true, "blocks": true, "blksize": true,
}

// volatileDir are the Stats fields of a directory that differ between
// file systems: tmpfs and ext4 count a directory's subdirectories in its
// nlink, btrfs and APFS give 1, and its size is 0 on btrfs and APFS, 4096
// on ext4 and grows with its entries on tmpfs.
var volatileDir = map[string]bool{"nlink": true, "size": true}

// mask drops the volatile fields of the Stats in v, all of them, or with
// live only those two reads of one tree may see differ.
func mask(v any, live bool) any {
	switch x := v.(type) {
	case map[string]any:
		_, isStats := x["isFile"]
		isDir := x["isDirectory"] == true
		out := map[string]any{}
		for k, e := range x {
			if isStats && volatile[k] && (!live || k == "atimeMs" || k == "birthtimeMs") {
				continue
			}
			if isStats && isDir && volatileDir[k] && !live {
				continue
			}
			out[k] = mask(e, live)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = mask(e, live)
		}
		return out
	}
	return v
}

// compareCases fails for each case whose result differs.
func compareCases(t *testing.T, want, got map[string]any, live bool) {
	t.Helper()
	for name, w := range want {
		g, ok := got[name]
		if !ok {
			t.Errorf("%s: missing in moejs", name)
			continue
		}
		wj, _ := json.Marshal(mask(w, live))
		gj, _ := json.Marshal(mask(g, live))
		if string(wj) != string(gj) {
			t.Errorf("%s:\n  node:  %s\n  moejs: %s", name, wj, gj)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s: missing in node", name)
		}
	}
}

func goldenCases(t *testing.T) map[string]map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/fs_node.json")
	require.NoError(t, err)
	var golden map[string]map[string]any
	require.NoError(t, json.Unmarshal(raw, &golden))
	return golden
}

// realDir returns a new temporary directory with its links resolved, as
// Node's realpath gives it.
func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

// platformGolden adjusts only known Linux-vs-Darwin OS errno/mode/APFS-case
// differences in the checked-in Linux golden file without suppressing
// arbitrary errno values or real semantic regressions.
func platformGolden(part string, cases map[string]any) map[string]any {
	if runtime.GOOS != "darwin" {
		return cases
	}
	out := make(map[string]any, len(cases))
	for name, v := range cases {
		if part == "read" && name == "glob DIR/*" {
			out[name] = map[string]any{"ok": []any{"DIR/a.txt", "DIR/sub"}}
			continue
		}
		if part == "write" && name == "unlink EISDIR" {
			if m, ok := v.(map[string]any); ok {
				if e, ok := m["err"].(map[string]any); ok && e["code"] == "EISDIR" {
					out[name] = map[string]any{
						"err": map[string]any{
							"name":    "Error",
							"code":    "EPERM",
							"errno":   float64(-1),
							"syscall": "unlink",
							"path":    "dir2",
							"message": "EPERM: operation not permitted, unlink 'dir2'",
							"keys":    []any{"errno", "code", "syscall", "path"},
						},
					}
					continue
				}
			}
		}
		if part == "write" && name == "copyFile EISDIR" {
			if m, ok := v.(map[string]any); ok {
				if e, ok := m["err"].(map[string]any); ok && e["code"] == "EISDIR" {
					out[name] = map[string]any{
						"err": map[string]any{
							"name":    "Error",
							"code":    "ENOTSUP",
							"errno":   float64(-45),
							"syscall": "copyfile",
							"path":    "dir",
							"dest":    "x",
							"message": "ENOTSUP: operation not supported on socket, copyfile 'dir' -> 'x'",
							"keys":    []any{"errno", "code", "syscall", "path", "dest"},
						},
					}
					continue
				}
			}
		}
		out[name] = darwinAdjustValue(v)
	}
	return out
}

func darwinAdjustValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = darwinAdjustValue(e)
		}
		if out["code"] == "ELOOP" && out["errno"] == float64(-40) {
			out["errno"] = float64(-62)
		}
		if out["code"] == "ENOTEMPTY" && out["errno"] == float64(-39) {
			out["errno"] = float64(-66)
		}
		if out["isSymbolicLink"] == true && out["mode"] == float64(41471) {
			out["mode"] = float64(41453)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = darwinAdjustValue(e)
		}
		return out
	}
	return v
}

var expectedGlobSymlinkEntries = []string{
	"linkdir/a.txt",
	"linkdir/sub",
	"src/up/a.txt",
	"src/up/sub",
}

type fsRawDiff struct {
	name      string
	nodeJSON  string
	moejsJSON string
	nodeOnly  []string
	moejsOnly []string
}

func extractGlobList(v any) ([]string, bool) {
	switch x := v.(type) {
	case map[string]any:
		arr, ok := x["ok"].([]any)
		if !ok {
			return nil, false
		}
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

func stringSetDiff(a, b []string) []string {
	bset := make(map[string]bool, len(b))
	for _, s := range b {
		bset[s] = true
	}
	var out []string
	for _, s := range a {
		if !bset[s] {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

func collectRawDiffs(want, got map[string]any, live bool) (raw []fsRawDiff, missingInMoejs, missingInNode []string) {
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		w := want[name]
		g, ok := got[name]
		if !ok {
			missingInMoejs = append(missingInMoejs, name)
			continue
		}
		wj, _ := json.Marshal(mask(w, live))
		gj, _ := json.Marshal(mask(g, live))
		if string(wj) != string(gj) {
			d := fsRawDiff{name: name, nodeJSON: string(wj), moejsJSON: string(gj)}
			if wl, ok1 := extractGlobList(w); ok1 {
				if gl, ok2 := extractGlobList(g); ok2 {
					d.nodeOnly = stringSetDiff(wl, gl)
					d.moejsOnly = stringSetDiff(gl, wl)
				}
			}
			raw = append(raw, d)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			missingInNode = append(missingInNode, name)
		}
	}
	slices.Sort(missingInNode)
	return raw, missingInMoejs, missingInNode
}

// isAllowedGlobBoundaryDiff enforces that the only permitted difference between
// raw Node fs.glob and moejs glob is the documented symlink-traversal boundary
// on "glob **/*" and "glob exclude" (followSymlinks=false never descends into
// directory symlinks, preventing symlink-mediated traversal as in TestSandbox).
func isAllowedGlobBoundaryDiff(d fsRawDiff) bool {
	if d.name != "glob **/*" && d.name != "glob exclude" {
		return false
	}
	return len(d.moejsOnly) == 0 && slices.Equal(d.nodeOnly, expectedGlobSymlinkEntries)
}

func isCaseInsensitiveFS(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "DIR"))
	return err == nil
}

func compareReadWithPolicy(t *testing.T, want, got map[string]any, live bool, label string) {
	t.Helper()
	raw, missingMoejs, missingNode := collectRawDiffs(want, got, live)
	for _, name := range missingMoejs {
		t.Errorf("%s: %s: missing in moejs", label, name)
	}
	for _, name := range missingNode {
		t.Errorf("%s: %s: missing in node", label, name)
	}
	var allowed []fsRawDiff
	var unexplained []fsRawDiff
	for _, d := range raw {
		if isAllowedGlobBoundaryDiff(d) {
			allowed = append(allowed, d)
		} else {
			unexplained = append(unexplained, d)
		}
	}
	if len(allowed) > 0 {
		for _, d := range allowed {
			t.Logf("[%s] policy-allowed boundary diff %q: nodeOnly=%v moejsOnly=%v (rationale: followSymlinks=false does not traverse directory symlinks under **/*; revisit if Node aligns **/* with ** or moejs changes glob symlink contract)", label, d.name, d.nodeOnly, d.moejsOnly)
		}
	}
	for _, d := range unexplained {
		t.Errorf("%s: %s (unexplained diff; nodeOnly=%v moejsOnly=%v):\n  node:  %s\n  moejs: %s", label, d.name, d.nodeOnly, d.moejsOnly, d.nodeJSON, d.moejsJSON)
	}
}

func TestNodeDiffRead(t *testing.T) {
	dir := realDir(t)
	makeSpecTree(t, dir)
	// With Write, so that access(W_OK) checks the mode as Node.js does.
	got := runProbe(t, "read", dir, true)
	compareReadWithPolicy(t, platformGolden("read", goldenCases(t)["read"]), got, false, "golden")
	if bin := os.Getenv("MOEJS_NODE"); bin != "" {
		verOut, err := exec.Command(bin, "-v").Output()
		require.NoError(t, err)
		cmd := exec.Command(bin, "--no-warnings", "testdata/fsgen.mjs", "read", dir)
		raw, err := cmd.Output()
		require.NoError(t, err)
		var live map[string]any
		require.NoError(t, json.Unmarshal(raw, &live))
		t.Logf("live read audit: os=%s/%s case_insensitive_fs=%v node=%s", runtime.GOOS, runtime.GOARCH, isCaseInsensitiveFS(dir), strings.TrimSpace(string(verOut)))
		compareReadWithPolicy(t, live, got, true, "live-node")
	}
}

func TestNodeDiffWrite(t *testing.T) {
	dir := realDir(t)
	makeSpecTree(t, dir)
	got := runProbe(t, "write", dir, true)
	compareCases(t, platformGolden("write", goldenCases(t)["write"]), got, false)
	if bin := os.Getenv("MOEJS_NODE"); bin != "" {
		verOut, err := exec.Command(bin, "-v").Output()
		require.NoError(t, err)
		cmd := exec.Command(bin, "--no-warnings", "testdata/fsgen.mjs")
		raw, err := cmd.Output()
		require.NoError(t, err)
		var all map[string]map[string]any
		require.NoError(t, json.Unmarshal(raw, &all))
		liveWrite := all["write"]
		require.NotEmpty(t, liveWrite)
		t.Logf("live write audit: os=%s/%s case_insensitive_fs=%v node=%s", runtime.GOOS, runtime.GOARCH, isCaseInsensitiveFS(dir), strings.TrimSpace(string(verOut)))
		compareCases(t, liveWrite, got, false)
	}
}

func TestNodeDiffWriteSideEffects(t *testing.T) {
	root := realDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "dir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "existing.txt"), []byte("keep"), 0o644))

	h := newHarness(t, node.Options{FS: &node.FSOptions{Root: root, Write: true}})
	res := h.run(`
const res = {};
try { fs.unlinkSync("dir"); } catch (e) { res.unlink = { code: e.code, errno: e.errno, syscall: e.syscall }; }
try { fs.copyFileSync("dir", "missing.txt"); } catch (e) { res.copyMissing = { code: e.code, errno: e.errno, syscall: e.syscall }; }
try { fs.copyFileSync("dir", "existing.txt"); } catch (e) { res.copyExisting = { code: e.code, errno: e.errno, syscall: e.syscall }; }
return JSON.stringify(res);
`)
	var got map[string]map[string]any
	require.NoError(t, json.Unmarshal([]byte(res), &got))

	wantUnlinkCode, wantUnlinkErrno := "EISDIR", float64(-21)
	wantCopyCode, wantCopyErrno := "EISDIR", float64(-21)
	if runtime.GOOS == "darwin" {
		wantUnlinkCode, wantUnlinkErrno = "EPERM", float64(-1)
		wantCopyCode, wantCopyErrno = "ENOTSUP", float64(-45)
	}
	require.Equal(t, map[string]any{"code": wantUnlinkCode, "errno": wantUnlinkErrno, "syscall": "unlink"}, got["unlink"])
	require.Equal(t, map[string]any{"code": wantCopyCode, "errno": wantCopyErrno, "syscall": "copyfile"}, got["copyMissing"])
	require.Equal(t, map[string]any{"code": wantCopyCode, "errno": wantCopyErrno, "syscall": "copyfile"}, got["copyExisting"])

	info, err := os.Stat(filepath.Join(root, "dir"))
	require.NoError(t, err)
	require.True(t, info.IsDir())
	_, err = os.Stat(filepath.Join(root, "missing.txt"))
	require.ErrorIs(t, err, os.ErrNotExist)
	data, err := os.ReadFile(filepath.Join(root, "existing.txt"))
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
}
