package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// releaseTarball builds the exact layout release.yml produces: everything
// under a version directory, extensions in pidux-extensions/, test files
// already stripped (the entry below keeps one in to prove they are ignored).
func releaseTarball(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{
			Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("tar body %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func binEntry() string {
	return "piduxd-1.5.82/bin/piduxd-linux-" + runtime.GOARCH
}

func stageFrom(t *testing.T, files map[string]string) *stagedUpdate {
	t.Helper()
	st, err := stageTar(bytes.NewReader(releaseTarball(t, files)), t.TempDir(), "piduxd-linux-"+runtime.GOARCH)
	if err != nil {
		t.Fatalf("stageTar: %v", err)
	}
	return st
}

// The self-update path looked for "extension/pidux.ts" — a name the release
// tarball has never contained, because release.yml ships pidux-extensions/*.ts.
// The match could not fire, so an in-app update installed a new daemon on top
// of the extensions the device already had, and reported success ("extension":
// ""). That silently decides whether new extensions ever reach an installed
// device: pidux-extensions/pidux-approval.ts (the involved-mode gate) would
// have shipped to fresh installs only.
func TestStageTarFindsWhatTheReleaseActuallyShips(t *testing.T) {
	st := stageFrom(t, map[string]string{
		binEntry(): "BINARY",
		"piduxd-1.5.82/pidux-extensions/pidux.ts":          "MAIN EXT",
		"piduxd-1.5.82/pidux-extensions/pidux-approval.ts": "INVOLVED GATE",
		// pi loads every .ts in the extensions dir, so a test file must not
		// ride along even if one slips into a tarball.
		"piduxd-1.5.82/pidux-extensions/pidux.test.ts": "TEST FILE",
		// The name the old matcher wanted. Nothing produces it; matching it
		// again would hide the bug instead of fixing it.
		"piduxd-1.5.82/extension/pidux.ts": "DEAD PATH",
		// Path traversal out of the staging dir.
		"piduxd-1.5.82/pidux-extensions/../../evil.ts": "EVIL",
	})

	binBytes, err := os.ReadFile(st.bin)
	if err != nil {
		t.Fatalf("binary was not staged: %v", err)
	}
	if string(binBytes) != "BINARY" {
		t.Errorf("binary = %q, want BINARY", binBytes)
	}

	got := map[string]string{}
	for name, path := range st.exts {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("extension %s not staged: %v", name, err)
		}
		got[name] = string(b)
	}
	want := map[string]string{"pidux.ts": "MAIN EXT", "pidux-approval.ts": "INVOLVED GATE"}
	if len(got) != len(want) {
		t.Fatalf("staged extensions = %v, want exactly %v", got, want)
	}
	for name, body := range want {
		if got[name] != body {
			t.Errorf("extension %s = %q, want %q", name, got[name], body)
		}
	}
}

func TestStageTarWithoutABinaryIsAnError(t *testing.T) {
	_, err := stageTar(bytes.NewReader(releaseTarball(t, map[string]string{
		"piduxd-1.5.82/pidux-extensions/pidux.ts": "MAIN EXT",
	})), t.TempDir(), "piduxd-linux-"+runtime.GOARCH)
	if err == nil {
		t.Fatal("a tarball with no binary for this platform must not be staged")
	}
}

// Installing extensions is the one place this code writes into a user's tree,
// and on a dev box ~/.pi/agent/extensions/* are symlinks into the repo
// (install.sh). Writing through one would overwrite source with the release
// copy, so the install replaces the entry instead of following it.
func TestInstallExtensionsReplacesSymlinksInsteadOfWritingThroughThem(t *testing.T) {
	home := t.TempDir()
	repoFile := filepath.Join(t.TempDir(), "pidux.ts")
	if err := os.WriteFile(repoFile, []byte("REPO COPY"), 0o644); err != nil {
		t.Fatal(err)
	}
	dstDir := filepath.Join(home, ".pi", "agent", "extensions")
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repoFile, filepath.Join(dstDir, "pidux.ts")); err != nil {
		t.Fatal(err)
	}

	st := stageFrom(t, map[string]string{
		binEntry(): "BINARY",
		"piduxd-1.5.82/pidux-extensions/pidux.ts":          "RELEASE COPY",
		"piduxd-1.5.82/pidux-extensions/pidux-approval.ts": "INVOLVED GATE",
	})
	n, err := installExtensions(st, home)
	if err != nil {
		t.Fatalf("installExtensions: %v", err)
	}
	if n != 2 {
		t.Fatalf("installed %d extensions, want 2", n)
	}

	linked, err := os.ReadFile(repoFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(linked) != "REPO COPY" {
		t.Errorf("the update wrote through the symlink into the repo: %q", linked)
	}
	installed, err := os.ReadFile(filepath.Join(dstDir, "pidux.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if string(installed) != "RELEASE COPY" {
		t.Errorf("installed pidux.ts = %q, want RELEASE COPY", installed)
	}
	if fi, err := os.Lstat(filepath.Join(dstDir, "pidux.ts")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Error("pidux.ts is still a symlink; the release copy is not what pi will load")
	}
	if _, err := os.Stat(filepath.Join(dstDir, "pidux-approval.ts")); err != nil {
		t.Error("a brand-new extension in the release was not installed — involved mode stays inert on updated devices")
	}
}

func TestInstallExtensionsCreatesTheDirectory(t *testing.T) {
	home := t.TempDir()
	st := stageFrom(t, map[string]string{
		binEntry(): "BINARY",
		"piduxd-1.5.82/pidux-extensions/pidux.ts": "MAIN EXT",
	})
	if _, err := installExtensions(st, home); err != nil {
		t.Fatalf("installExtensions: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".pi", "agent", "extensions", "pidux.ts")); err != nil {
		t.Errorf("device with no ~/.pi/agent/extensions got nothing: %v", err)
	}
}
