package sema

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bholten/idlc-go/internal/parser"
)

func validateSrc(t *testing.T, name, src string, opts ValidateOptions) []string {
	t.Helper()

	f, err := parser.Parse(name+".idl", []byte(src))

	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	if opts.FileClassName == "" {
		opts.FileClassName = name
	}

	var msgs []string

	for _, d := range Validate(f, opts) {
		msgs = append(msgs, d.Msg)
	}

	return msgs
}

func wantOne(t *testing.T, msgs []string, substr string) {
	t.Helper()

	if len(msgs) != 1 || !strings.Contains(msgs[0], substr) {
		t.Errorf("diagnostics = %q, want exactly one containing %q", msgs, substr)
	}
}

func TestValidateCleanFile(t *testing.T) {
	msgs := validateSrc(t, "Clean", `package probe;

import engine.core.ManagedObject;
include system.util.Vector;

class Clean extends ManagedObject {
	protected int value;
	protected Vector<unsigned long> ids;
	protected Vector<Clean> peers;

	public Clean() {
		value = 0;
	}

	public native Clean next(ManagedObject other, final string name);

	public int getValue() {
		return value;
	}
}
`, ValidateOptions{})

	if len(msgs) != 0 {
		t.Errorf("unexpected diagnostics: %q", msgs)
	}
}

func TestValidateClassNameMustMatchFile(t *testing.T) {
	msgs := validateSrc(t, "FileName", `package probe;

class OtherName extends ManagedObject {
}
`, ValidateOptions{})

	wantOne(t, msgs, "the public type 'FileName' must be defined in its own file")
}

func TestValidateUnresolvedImport(t *testing.T) {
	resolve := func(path string) error {
		if path == "probe.Missing" {
			return errors.New("not there")
		}

		return nil
	}

	msgs := validateSrc(t, "Importer", `package probe;

import engine.core.ManagedObject;
import probe.Missing;

class Importer extends ManagedObject {
	protected Missing m;
}
`, ValidateOptions{ResolveImport: resolve})

	// One error for the import; the type it would have brought into
	// scope is not reported a second time at its use.
	wantOne(t, msgs, "class 'probe.Missing' not found")
}

func TestValidateUnknownTypes(t *testing.T) {
	msgs := validateSrc(t, "Types", `package probe;

include system.util.Vector;

class Types extends ManagedObject {
	protected Typo field;
	protected Vector<Tpyo> list;

	public native Unknwon get(Mispelt arg);
}
`, ValidateOptions{})

	if len(msgs) != 4 {
		t.Fatalf("diagnostics = %q, want 4", msgs)
	}

	for i, name := range []string{"Typo", "Tpyo", "Unknwon", "Mispelt"} {
		if want := "type '" + name + "' does not exists"; msgs[i] != want {
			t.Errorf("diagnostic %d = %q, want %q", i, msgs[i], want)
		}
	}
}

func TestValidateUndefinedParent(t *testing.T) {
	msgs := validateSrc(t, "Orphan", `package probe;

class Orphan extends NoSuchParent {
}
`, ValidateOptions{})

	wantOne(t, msgs, "unable to extend non-defined class 'NoSuchParent'")
}

func TestValidateMissingBodies(t *testing.T) {
	msgs := validateSrc(t, "Bodies", `package probe;

class Bodies extends ManagedObject {
	public Bodies(int v);

	public int forgotBody();

	public abstract int abstractIsNotEnough();

	public native int nativeIsFine();

	public abstract native int abstractNativeIsFine();
}
`, ValidateOptions{})

	if len(msgs) != 3 {
		t.Fatalf("diagnostics = %q, want 3", msgs)
	}

	if !strings.Contains(msgs[0], "missing constructor body") {
		t.Errorf("diagnostic 0 = %q", msgs[0])
	}

	for _, m := range msgs[1:] {
		if !strings.Contains(m, "missing method body") {
			t.Errorf("diagnostic = %q, want a missing-method-body error", m)
		}
	}
}

func TestValidateDuplicateField(t *testing.T) {
	msgs := validateSrc(t, "Dup", `package probe;

class Dup extends ManagedObject {
	protected int value;
	protected float value;
}
`, ValidateOptions{})

	wantOne(t, msgs, "class member hash code conflict detected between Dup.value and Dup.value")
}

// registryFromIDLs writes each IDL into a temp tree and loads it, so
// the registry knows the classes the way a real compile would.
func registryFromIDLs(t *testing.T, files map[string]string) *Registry {
	t.Helper()

	dir := t.TempDir()

	for rel, src := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))

		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	reg := NewRegistry()

	if err := reg.LoadFromDir(dir); err != nil {
		t.Fatal(err)
	}

	return reg
}

// HashBase.zggqde and HashChild.tetsqeix are different names with the
// same CRC-32/BZIP2 (0xc9299a0a). The child stores its field under a
// key its parent already uses, so one would shadow the other on disk.
func TestValidateInheritedFieldHashCollision(t *testing.T) {
	const base = `package probe;

class HashBase extends ManagedObject {
	protected int zggqde;
}
`
	const child = `package probe;

import probe.HashBase;

class HashChild extends HashBase {
	protected int tetsqeix;
	protected int harmless;
}
`

	reg := registryFromIDLs(t, map[string]string{
		"probe/HashBase.idl":  base,
		"probe/HashChild.idl": child,
	})

	msgs := validateSrc(t, "HashChild", child, ValidateOptions{Registry: reg})

	wantOne(t, msgs, "class member hash code conflict detected between HashChild.tetsqeix and HashBase.zggqde")
}

func TestValidateExtendsNativeClass(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "PlainCpp.h"), []byte("class PlainCpp {};\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry()

	if err := reg.LoadHeadersFromDir(dir); err != nil {
		t.Fatal(err)
	}

	msgs := validateSrc(t, "Derived", `package probe;

include PlainCpp;

class Derived extends PlainCpp {
}
`, ValidateOptions{Registry: reg})

	wantOne(t, msgs, "unable to extend native class 'PlainCpp'. use implements instead")
}
