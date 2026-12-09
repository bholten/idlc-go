package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const lockedIDL = `package probe;

import engine.core.ManagedObject;

class Locked extends ManagedObject {
	protected int value;

	@preLocked
	public native void setValue(int v);

	@arg1preLocked
	public native void touch(ManagedObject other);
}
`

const managedObjectIDL = `package engine.core;

class ManagedObject {
	protected int persistenceLevel;

	public native void updateToDatabase();
}
`

// writeTree lays out a minimal -sd tree holding one IDL and returns
// the source dir plus the paths the compile will produce.
func writeTree(t *testing.T) (sd, header, source string) {
	t.Helper()

	sd = t.TempDir()
	pkg := filepath.Join(sd, "probe")

	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(pkg, "Locked.idl"), []byte(lockedIDL), 0o644); err != nil {
		t.Fatal(err)
	}

	// Imports have to resolve, so give the tree its root class.
	core := filepath.Join(sd, "engine", "core")

	if err := os.MkdirAll(core, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(core, "ManagedObject.idl"), []byte(managedObjectIDL), 0o644); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(sd, "autogen", "probe")

	return sd, filepath.Join(out, "Locked.h"), filepath.Join(out, "Locked.cpp")
}

func runCompat(t *testing.T, args ...string) {
	t.Helper()

	var stdout, stderr bytes.Buffer

	if rc := Run(args, &stdout, &stderr); rc != 0 {
		t.Fatalf("idlc-go %v: exit %d\nstderr: %s", args, rc, stderr.String())
	}
}

// backdate pushes a file's mtime into the past so a rewrite is
// detectable regardless of filesystem timestamp granularity.
func backdate(t *testing.T, path string) time.Time {
	t.Helper()

	old := time.Now().Add(-time.Hour).Truncate(time.Second)

	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}

	return old
}

func mtime(t *testing.T, path string) time.Time {
	t.Helper()

	info, err := os.Stat(path)

	if err != nil {
		t.Fatal(err)
	}

	return info.ModTime()
}

// An unchanged output must keep its mtime: a touched header makes every
// translation unit that includes it recompile.
func TestUnchangedOutputsAreNotRewritten(t *testing.T) {
	sd, header, source := writeTree(t)
	args := []string{"-outdir", "autogen", "-silence", "-sd", sd, "probe/Locked.idl"}

	runCompat(t, args...)

	oldHeader := backdate(t, header)
	oldSource := backdate(t, source)

	runCompat(t, args...)

	if got := mtime(t, header); !got.Equal(oldHeader) {
		t.Errorf("header was rewritten: mtime %v, want %v", got, oldHeader)
	}

	if got := mtime(t, source); !got.Equal(oldSource) {
		t.Errorf("source was rewritten: mtime %v, want %v", got, oldSource)
	}
}

// `-rbcpp` forces the .cpp to be rewritten (the build declares it as
// the IDL rule's output, so it must end up newer than the .idl) but
// still leaves an unchanged header alone.
func TestRbcppRewritesOnlySource(t *testing.T) {
	sd, header, source := writeTree(t)
	args := []string{"-outdir", "autogen", "-silence", "-rbcpp", "-sd", sd, "probe/Locked.idl"}

	runCompat(t, args...)

	oldHeader := backdate(t, header)
	oldSource := backdate(t, source)

	runCompat(t, args...)

	if got := mtime(t, header); !got.Equal(oldHeader) {
		t.Errorf("header was rewritten under -rbcpp: mtime %v, want %v", got, oldHeader)
	}

	if got := mtime(t, source); !got.After(oldSource) {
		t.Errorf("source was not rewritten under -rbcpp: mtime %v", got)
	}
}

// A changed output must be replaced, and no temporary files may be
// left behind.
func TestChangedOutputIsReplaced(t *testing.T) {
	sd, header, _ := writeTree(t)
	args := []string{"-outdir", "autogen", "-silence", "-sd", sd, "probe/Locked.idl"}

	runCompat(t, args...)

	want, err := os.ReadFile(header)

	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(header, []byte("stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runCompat(t, args...)

	got, err := os.ReadFile(header)

	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, want) {
		t.Errorf("stale header was not replaced")
	}

	entries, err := os.ReadDir(filepath.Dir(header))

	if err != nil {
		t.Fatal(err)
	}

	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Errorf("temporary file left behind: %s", e.Name())
		}
	}
}

// `-noprelocks` drops the stub's lock assertions; without it they are
// present.
func TestNoPreLocksDropsAsserts(t *testing.T) {
	sd, _, source := writeTree(t)

	runCompat(t, "-outdir", "autogen", "-silence", "-sd", sd, "probe/Locked.idl")

	with, err := os.ReadFile(source)

	if err != nil {
		t.Fatal(err)
	}

	if n := strings.Count(string(with), "isLockedByCurrentThread"); n != 2 {
		t.Fatalf("default compile: %d lock asserts, want 2", n)
	}

	runCompat(t, "-outdir", "autogen", "-silence", "-noprelocks", "-sd", sd, "probe/Locked.idl")

	without, err := os.ReadFile(source)

	if err != nil {
		t.Fatal(err)
	}

	if n := strings.Count(string(without), "isLockedByCurrentThread"); n != 0 {
		t.Errorf("-noprelocks compile: %d lock asserts, want 0", n)
	}
}

// A file with semantic errors must fail, name each problem with its
// line, and write no output.
func TestSemanticErrorsFailWithoutOutput(t *testing.T) {
	sd, header, source := writeTree(t)

	const bad = `package probe;

import engine.core.ManagedObject;
import probe.Missing;

class Broken extends ManagedObject {
	protected Typo field;

	public int forgotBody();
}
`
	if err := os.WriteFile(filepath.Join(sd, "probe", "Broken.idl"), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer

	rc := Run([]string{"-outdir", "autogen", "-silence", "-sd", sd, "probe/Broken.idl"}, &stdout, &stderr)

	if rc != 1 {
		t.Fatalf("exit %d, want 1\nstderr: %s", rc, stderr.String())
	}

	for _, want := range []string{
		"probe/Broken.idl(4): class 'probe.Missing' not found",
		"probe/Broken.idl(7): type 'Typo' does not exists",
		"probe/Broken.idl(9): missing method body, or declare abstract or native",
		"3 errors",
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr missing %q:\n%s", want, stderr.String())
		}
	}

	out := filepath.Dir(header)
	_ = source

	if _, err := os.Stat(filepath.Join(out, "Broken.h")); !os.IsNotExist(err) {
		t.Errorf("Broken.h was written despite errors")
	}
}

// An import that points at an IDL which does not parse is an error in
// the importer, not something to compile past.
func TestImportOfBrokenIDLFails(t *testing.T) {
	sd, _, _ := writeTree(t)

	if err := os.WriteFile(filepath.Join(sd, "probe", "Garbled.idl"), []byte("package probe;\n\nclass Garbled extends {{{\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	const user = `package probe;

import engine.core.ManagedObject;
import probe.Garbled;

class User extends ManagedObject {
	protected int value;
}
`
	if err := os.WriteFile(filepath.Join(sd, "probe", "User.idl"), []byte(user), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer

	rc := Run([]string{"-outdir", "autogen", "-silence", "-sd", sd, "probe/User.idl"}, &stdout, &stderr)

	if rc != 1 || !strings.Contains(stderr.String(), "probe/User.idl(4): class 'probe.Garbled' not found") {
		t.Errorf("exit %d, stderr:\n%s", rc, stderr.String())
	}
}
