package sema

import (
	"fmt"
	"sort"
	"strings"

	"github.com/bholten/idlc-go/internal/hash"
	"github.com/bholten/idlc-go/internal/lexer"
	"github.com/bholten/idlc-go/internal/parser"
)

// Diagnostic is one semantic error found in an IDL file.
type Diagnostic struct {
	Pos lexer.Pos
	Msg string
}

// ValidateOptions configures Validate. Every field is optional; a zero
// value skips the check that needs it.
type ValidateOptions struct {
	// FileClassName is the IDL file's base name without the extension.
	// The class declared in the file must carry the same name, because
	// the build expects `<File>.h` / `<File>.cpp` to come out.
	FileClassName string

	// ResolveImport reports whether an `import` / `include` path (dotted,
	// e.g. "server.zone.Zone") can be found on the source path. A nil
	// error means it resolves.
	ResolveImport func(path string) error

	// Registry supplies the classes known from the source tree: the
	// parent chain for the field-hash check, and which names are IDL
	// classes as opposed to plain C++ headers.
	Registry *Registry
}

// Validate runs the semantic checks the Java compiler performs while
// parsing, so that a mistake in an IDL file fails the IDL step with a
// message pointing at the IDL — instead of surfacing later as a C++
// compile error in generated code, or not at all. It returns every
// problem found, in source order.
//
// The checks, with the Java compiler's wording where it has one:
//
//   - the class must be named after its file
//   - every import/include must resolve
//   - the parent must be a defined IDL class (not a plain C++ class)
//   - every type used in a field, parameter or return must exist
//   - a method or constructor without a body must be `native`
//   - no two persisted-field name hashes may collide along the
//     inheritance chain (the hash is the on-disk key for the field)
func Validate(f *parser.File, opts ValidateOptions) []Diagnostic {
	if f == nil || f.Class == nil {
		return nil
	}

	v := &validator{file: f, opts: opts, known: map[string]bool{}}
	c := f.Class

	if opts.FileClassName != "" && c.Name != opts.FileClassName {
		v.errorf(c.Pos, "the public type '%s' must be defined in its own file", opts.FileClassName)
	}

	// Names that are in scope as types: the class itself, a handful the
	// Java compiler predefines, and whatever this file imports.
	v.known[c.Name] = true

	for _, n := range predefinedClasses {
		v.known[n] = true
	}

	for _, imp := range f.Imports {
		v.checkImport(imp.Pos, imp.Path)
	}

	for _, inc := range f.Includes {
		v.checkImport(inc.Pos, inc.Path)
	}

	if c.Base != "" {
		base := shortName(c.Base)

		switch {
		case !v.isKnownType(base):
			v.errorf(c.Pos, "unable to extend non-defined class '%s'", base)
		case v.isNativeClass(base):
			v.errorf(c.Pos, "unable to extend native class '%s'. use implements instead", base)
		}
	}

	for _, mem := range c.Members {
		switch m := mem.(type) {
		case *parser.Field:
			v.checkType(m.Type)
		case *parser.Constructor:
			v.checkParams(m.Params)

			if m.Body == nil && !m.Native {
				v.errorf(m.Pos, "missing constructor body, or declare native")
			}
		case *parser.Method:
			v.checkType(m.Return)
			v.checkParams(m.Params)

			if m.Body == nil && !m.Native {
				v.errorf(m.Pos, "missing method body, or declare abstract or native")
			}
		}
	}

	v.checkFieldHashes()

	sort.SliceStable(v.diags, func(i, j int) bool {
		return v.diags[i].Pos.Line < v.diags[j].Pos.Line
	})

	return v.diags
}

// predefinedClasses are in scope in every IDL file without an import
// (SymbolTree.initialize in the Java compiler).
var predefinedClasses = []string{"ManagedObject", "ManagedService", "Object", "ManagedReference", "WeakReference"}

type validator struct {
	file  *parser.File
	opts  ValidateOptions
	known map[string]bool // unqualified type names in scope
	diags []Diagnostic
}

func (v *validator) errorf(pos lexer.Pos, format string, args ...any) {
	v.diags = append(v.diags, Diagnostic{Pos: pos, Msg: fmt.Sprintf(format, args...)})
}

func (v *validator) checkImport(pos lexer.Pos, path string) {
	// The name is in scope either way, so one bad import does not also
	// produce an "unknown type" error at every use.
	v.known[shortName(path)] = true

	if v.opts.ResolveImport == nil {
		return
	}

	if err := v.opts.ResolveImport(path); err != nil {
		v.errorf(pos, "class '%s' not found: %v", path, err)
	}
}

func (v *validator) checkParams(params []parser.Param) {
	for _, p := range params {
		v.checkType(p.Type)
	}
}

// checkType reports a type name that is neither a built-in nor a class
// in scope, including the names inside a generic argument list.
func (v *validator) checkType(t parser.Type) {
	if name := shortName(t.Name); !v.isKnownType(name) {
		v.errorf(t.Pos, "type '%s' does not exists", name)
	}

	for _, name := range identifiers(t.Generics) {
		if !v.isKnownType(name) {
			v.errorf(t.Pos, "type '%s' does not exists", name)
		}
	}
}

// isKnownType reports whether name is usable as a type here. The Java
// compiler requires an import for every class; we additionally accept
// any class found on the source path, so this flags names that exist
// nowhere (typos, deleted classes) without second-guessing imports.
func (v *validator) isKnownType(name string) bool {
	if name == "" || isBuiltinTypeWord(name) || v.known[name] {
		return true
	}

	return v.opts.Registry.KnownShortNames()[name]
}

// isNativeClass reports whether name is known only as a plain C++
// class — found as a header, with no IDL behind it. Such a class has
// no Implementation/Adapter/POD companions to derive from.
func (v *validator) isNativeClass(name string) bool {
	reg := v.opts.Registry

	if reg == nil {
		return false
	}

	for _, n := range predefinedClasses {
		if n == name {
			return false
		}
	}

	if _, isIDL := reg.classMeta[name]; isIDL {
		return false
	}

	return reg.KnownShortNames()[name]
}

// checkFieldHashes reports two fields whose name hashes collide, within
// this class or between this class and an ancestor. A field is stored
// under the hash of `Class.field`; readObjectMember hands unrecognised
// hashes to the parent, so a collision anywhere along the chain would
// make one field shadow the other in the database.
func (v *validator) checkFieldHashes() {
	c := v.file.Class
	seen := map[uint32]string{}

	// Ancestors first, so a collision is reported against this class's
	// field (which is the one the author can see and rename).
	if reg := v.opts.Registry; reg != nil {
		visited := map[string]bool{c.Name: true}

		for cur := c.Base; cur != "" && !visited[cur]; {
			visited[cur] = true
			meta, ok := reg.classMeta[cur]

			if !ok {
				break
			}

			for _, fld := range meta.Fields {
				full := cur + "." + fld.Name
				seen[hash.NameHash(full)] = full
			}

			cur = meta.Parent
		}
	}

	for _, mem := range c.Members {
		fld, ok := mem.(*parser.Field)

		if !ok {
			continue
		}

		full := c.Name + "." + fld.Name
		h := hash.NameHash(full)

		if other, dup := seen[h]; dup {
			v.errorf(fld.Pos, "class member hash code conflict detected between %s and %s please modify one", full, other)
			continue
		}

		seen[h] = full
	}
}

// shortName returns the last segment of a dotted name.
func shortName(qname string) string {
	return qname[strings.LastIndex(qname, ".")+1:]
}

// isBuiltinTypeWord reports whether w is a built-in type or a word that
// is part of one (`unsigned long`).
func isBuiltinTypeWord(w string) bool {
	switch w {
	case "void", "boolean", "byte", "char", "short", "int", "long",
		"float", "double", "string", "unicode", "unsigned":
		return true
	}

	return IsPrimitive(w) || strings.HasPrefix(w, "unsigned ")
}

// identifiers returns the identifier-like words in s, in order.
func identifiers(s string) []string {
	var out []string

	for i := 0; i < len(s); {
		if !isIdentStart(s[i]) {
			// Skip numbers whole so `Vector<int>` style args with digits
			// never yield a bogus word.
			if s[i] >= '0' && s[i] <= '9' {
				for i < len(s) && isIdentPart(s[i]) {
					i++
				}

				continue
			}

			i++

			continue
		}

		j := i

		for j < len(s) && isIdentPart(s[j]) {
			j++
		}

		out = append(out, s[i:j])
		i = j
	}

	return out
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}
