package sema

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/bholten/idlc-go/internal/lexer"
	"github.com/bholten/idlc-go/internal/parser"
)

// Registry tracks which qualified `package.Class` names are defined as
// IDL classes elsewhere in the corpus. Used by the C++ emitter to
// distinguish forward-declarable imports (IDL classes get a `class X;`
// + `class XPOD;` block in the header) from imports that need a real
// `#include` (utility headers, the parent class, non-IDL types).
type Registry struct {
	idlClasses        map[string]bool // qualified "engine.core.ManagedObject" → true
	idlNoPOD          map[string]bool // subset of idlClasses with no POD companion
	nonManagedParents map[string]bool // class names (qualified or unqualified) whose subclasses skip forward-decl layout

	// externalHeaders holds qnames of `-cp` (engine3) C++ utility
	// headers we know exist (e.g. `engine.log.Logger` from
	// `engine/log/Logger.h`). They are NOT IDL classes — they don't
	// forward-decl, don't get wrapped in `Reference<>`, and don't
	// participate in classifies(). Tracked separately so the body
	// rewriter knows about them for `Class.X → Class::X` static-call
	// rewrites (`Logger.setLoggingName` → `Logger::setLoggingName`).
	externalHeaders map[string]bool

	// classMeta tracks per-class IDL metadata indexed by UNQUALIFIED
	// class name (e.g. "SceneObject") — populated by `LoadFromDir`
	// when it parses each .idl. Used to walk the inheritance chain
	// for rules that depend on transitive properties (e.g. "does any
	// ancestor declare finalize()?" — drives the POD dtor's
	// `finalize();` line).
	classMeta map[string]ClassMeta

	// parseErrors records IDL files LoadFromDir could not parse, keyed
	// by the path it read them from.
	parseErrors map[string]error

	// shortNames caches KnownShortNames; shortNamesSize records the
	// sizes of the maps it was derived from.
	shortNames     map[string]bool
	shortNamesSize [2]int
}

// ClassMeta is per-class IDL metadata the registry tracks for chain
// walks (parent lookups, transitive finalize, body-rewriter resolution
// of inherited field annotations, etc.).
type ClassMeta struct {
	Parent           string // unqualified parent name; "" for root classes
	DeclaresFinalize bool
	Fields           []ClassMetaField

	// MockMethods captures methods carrying a `@mock` annotation, in
	// source order. The `@mock` emit walks the class chain and emits
	// one `MOCK_METHODn(name, ret(args))` per entry — descendant first,
	// then parent, then grandparent. Only @mock-annotated methods
	// contribute; abstractness/visibility/native-ness are irrelevant.
	MockMethods []Method

	// IsLua records a class-level `@lua` annotation; LuaMethods are the
	// names of the methods its `Lua<Class>` wrapper exposes, in source
	// order. A `@lua` subclass registers its `@lua` ancestors' methods
	// in its own wrapper, so the emitter needs them for the whole chain.
	IsLua      bool
	LuaMethods []string
}

// ClassMetaField records the parts of a field declaration the body
// rewriter needs when resolving `super.field.X` or bare `field.X` to
// the right C++ unwrap form. We deliberately don't store the full
// `Field` here — only the bits that change body emit. Annotations on
// parent fields don't propagate to subclasses but the rewriter uses
// them when chasing inherited names.
type ClassMetaField struct {
	Name         string
	TypeName     string // unqualified IDL type name; the rewriter consults the registry for managed-vs-non-managed
	WeakRef      bool   // @weakReference  → ManagedWeakReference<T*>; body needs `.getForUpdate().get()->`
	Dereferenced bool   // @dereferenced   → by-value; body uses `(&field)->` for member access
}

func NewRegistry() *Registry {
	return &Registry{idlClasses: map[string]bool{}}
}

// Add registers an IDL class qname (e.g.
// "server.zone.objects.creature.CreatureObject"). Use when the IDL
// for the class isn't part of the source-dir scan but is known to be
// IDL-defined — for instance, when matching against goldens that were
// produced from a larger upstream corpus than the test fixtures cover.
func (r *Registry) Add(qname string) {
	r.idlClasses[qname] = true
}

// IsIDLClass reports whether the given qualified name corresponds to a
// known IDL-defined class.
func (r *Registry) IsIDLClass(qname string) bool {
	if r == nil {
		return false
	}

	return r.idlClasses[qname]
}

// classification of a class name for emitter rendering.
type classKind int

const (
	classUnknown classKind = iota // not a known IDL class — render as Reference<>/T*
	idlManaged                    // managed-object IDL class — render as ManagedReference<>
	idlNoPOD                      // IDL class without POD generation (forward-decl only, no XPOD)
)

// classifies looks up a name (unqualified or qualified) and returns
// how it should be rendered. Lookup tries the exact qname first, then
// trailing-segment match — IDL bodies typically use the unqualified
// name (e.g. `SceneObject`) while the registry stores qnames
// (`server.zone.objects.scene.SceneObject`).
//
// Exact-qname lookup: idlNoPOD takes priority over idlManaged because
// AddNoPOD inserts into BOTH maps (noPOD is the more specific mark,
// triggering `Reference<>` wraps rather than `ManagedReference<>`).
//
// Trailing-segment lookup: managed wins over noPOD when the same
// unqualified name resolves to qnames in both buckets — surfaced when
// running over the full Core3 source tree, where multiple paths can
// host same-named .h files (e.g. `server/zone/objects/scene/
// SceneObject.idl` IS the managed class, while `client/zone/objects/
// scene/SceneObject.h` is a separate stub that gets registered as
// noPOD via header scanning. The IDL author writing `SceneObject`
// in a server-side .idl means the managed one).
func (r *Registry) classifies(name string) classKind {
	if r == nil {
		return classUnknown
	}

	// Exact-qname match first: noPOD wins (more specific).
	if r.idlNoPOD[name] {
		return idlNoPOD
	}

	if r.idlClasses[name] {
		return idlManaged
	}

	// Trailing-segment fallback: managed wins over noPOD when both
	// have qnames ending in `.<name>`.
	hasManaged := false
	hasNoPOD := false

	for q := range r.idlClasses {
		i := strings.LastIndex(q, ".")

		if i < 0 || q[i+1:] != name {
			continue
		}

		if r.idlNoPOD[q] {
			hasNoPOD = true
		} else {
			hasManaged = true
		}
	}

	if hasManaged {
		return idlManaged
	}

	if hasNoPOD {
		return idlNoPOD
	}

	return classUnknown
}

// IsManagedShortName reports whether an unqualified class name resolves
// to an IDL-managed class (registered via `Add`, not `AddNoPOD`). Used
// by the body rewriter to decide whether `Type ident = expr;` should be
// wrapped as `ManagedReference<Type* > ident = expr;`.
func (r *Registry) IsManagedShortName(name string) bool {
	return r.classifies(name) == idlManaged
}

// IsNoPODShortName reports whether an unqualified class name resolves
// to an IDL no-POD class (registered via `AddNoPOD`).
func (r *Registry) IsNoPODShortName(name string) bool {
	return r.classifies(name) == idlNoPOD
}

// engine3ValueTypes is the hardcoded set of engine3-side class names
// that are by-value (do NOT need pointer-wrapping when used as a local
// variable in a body). These don't appear in `idlClasses` (no .idl
// file) so the registry's classifies() returns classUnknown for them
// — but the JAR knows they're value types and emits e.g.
// `String name = ...;` rather than `String* name = ...;`. Anything
// else loaded from `LoadExternalHeadersFromDir` is treated as
// pointer-wrappable (e.g. `engine.core.Task` → `Task* task = ...;`).
var engine3ValueTypes = map[string]bool{
	"String":        true,
	"UnicodeString": true,
	"Time":          true,
	"Vector3":       true,
	"Quaternion":    true,
	"Matrix4":       true,
	"AABB":          true,
	"Coordinate":    true,
	"StringId":      true,
	"Mutex":         true,
	"ReadWriteLock": true,
	"AtomicInteger": true,
	"AtomicBoolean": true,
	"AtomicLong":    true,
	"Logger":        true,
}

// IsEngine3ValueType reports whether the given unqualified class name
// is one of the engine3 value types — primitives in disguise that
// don't get pointer-wrapped in body local-var declarations.
func IsEngine3ValueType(name string) bool {
	return engine3ValueTypes[name]
}

// IsExternalHeaderShortName reports whether `name` is an external
// header that's NOT a value type — i.e., something we should treat as
// pointer-wrapped in body locals, like `engine.core.Task`.
func (r *Registry) IsExternalHeaderShortName(name string) bool {
	if r == nil || engine3ValueTypes[name] {
		return false
	}

	for q := range r.externalHeaders {
		if i := strings.LastIndex(q, "."); i >= 0 && q[i+1:] == name {
			return true
		}
	}

	return false
}

// AddNoPOD registers an IDL class that has no POD companion — its
// forward decl in headers omits the `class XPOD;` line.
func (r *Registry) AddNoPOD(qname string) {
	if r.idlNoPOD == nil {
		r.idlNoPOD = map[string]bool{}
	}

	r.idlNoPOD[qname] = true
	r.idlClasses[qname] = true
}

// IsNoPOD reports whether the given IDL class was registered as
// no-POD. Looks up by exact qname.
func (r *Registry) IsNoPOD(qname string) bool {
	if r == nil {
		return false
	}

	return r.idlNoPOD[qname]
}

// AddNonManagedParent registers a class name (typically a utility
// base class like `engine.util.Observable` or `engine.util.Observer`)
// whose subclasses skip the forward-decl layout — every IDL import
// becomes a regular `#include`. The JAR uses this layout when the
// class doesn't ultimately descend from a managed-object root.
func (r *Registry) AddNonManagedParent(name string) {
	if r.nonManagedParents == nil {
		r.nonManagedParents = map[string]bool{}
	}

	r.nonManagedParents[name] = true
}

// IsNonManagedParent reports whether the given parent name (usually
// the unqualified `Class.Base` value) is registered as non-managed.
// Matches by exact name and by trailing-segment of any registered
// qname.
func (r *Registry) IsNonManagedParent(name string) bool {
	if r == nil || name == "" {
		return false
	}

	if r.nonManagedParents[name] {
		return true
	}

	for q := range r.nonManagedParents {
		if i := strings.LastIndex(q, "."); i >= 0 && q[i+1:] == name {
			return true
		}
	}

	return false
}

// LoadFromDir scans dir recursively for .idl files, parses each, and
// records `package.Class` in the registry. For each class it also
// records `ClassMeta` (parent name, declares-finalize) keyed by
// unqualified class name — used by inheritance-chain walks. Files
// that fail to parse are skipped, and remembered for ParseError.
func (r *Registry) LoadFromDir(dir string) error {
	if r.classMeta == nil {
		r.classMeta = map[string]ClassMeta{}
	}

	return filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			return nil
		}

		if !strings.HasSuffix(path, ".idl") {
			return nil
		}

		src, err := os.ReadFile(path)

		if err != nil {
			return nil
		}

		f, err := parser.New(lexer.New(path, src)).ParseFile()

		if err != nil {
			// Remember the failure: the file is skipped here, but a
			// compile that imports it must not silently proceed as if
			// the class were fine.
			if r.parseErrors == nil {
				r.parseErrors = map[string]error{}
			}

			r.parseErrors[path] = err

			return nil
		}

		if f == nil || f.Class == nil {
			return nil
		}

		qname := f.Package + "." + f.Class.Name
		r.idlClasses[qname] = true

		meta := ClassMeta{Parent: f.Class.Base, IsLua: hasAnnotation(f.Class.Annotations, "lua")}

		if meta.IsLua {
			var methods []Method

			for _, mem := range f.Class.Members {
				if v, ok := mem.(*parser.Method); ok {
					methods = append(methods, lowerMethod(v))
				}
			}

			for _, lm := range LuaWrapperMethods(methods) {
				meta.LuaMethods = append(meta.LuaMethods, lm.Name)
			}
		}

		for _, mem := range f.Class.Members {
			switch v := mem.(type) {
			case *parser.Method:
				if v.Name == "finalize" {
					meta.DeclaresFinalize = true
				}

				if hasAnnotation(v.Annotations, "mock") {
					meta.MockMethods = append(meta.MockMethods, lowerMethod(v))
				}
			case *parser.Field:
				meta.Fields = append(meta.Fields, ClassMetaField{
					Name:         v.Name,
					TypeName:     v.Type.Name,
					WeakRef:      hasAnnotation(v.Annotations, "weakReference"),
					Dereferenced: hasAnnotation(v.Annotations, "dereferenced"),
				})
			}
		}

		r.classMeta[f.Class.Name] = meta

		return nil
	})
}

// IsAncestor reports whether `candidate` (unqualified) is anywhere in
// `startClass`'s inheritance chain — including `startClass` itself.
// Walks via `classMeta[]Parent`; stops when the chain reaches a class
// the registry doesn't know.
//
// Used by the header emitter to decide whether an `import` should be
// rendered as a regular `#include` (ancestor — already pulled in
// transitively via the parent's header) or as a forward-decl block
// (not an ancestor — only forward-needs).
func (r *Registry) IsAncestor(startClass, candidate string) bool {
	if r == nil || startClass == "" || candidate == "" {
		return false
	}

	visited := map[string]bool{}

	for cur := startClass; cur != ""; {
		if cur == candidate {
			return true
		}

		if visited[cur] {
			return false
		}

		visited[cur] = true
		meta, ok := r.classMeta[cur]

		if !ok {
			return false
		}

		cur = meta.Parent
	}

	return false
}

// LookupInheritedField walks the parent chain starting at `startClass`
// (typically the immediate parent's unqualified name) and returns the
// first field matching `name`. Stops walking when the chain reaches a
// class the registry doesn't know — e.g. `ManagedObject` if engine3
// wasn't scanned, which is fine because engine3 root classes don't
// declare the kinds of `@weakReference` / `@dereferenced` fields we
// care about for body rewrite.
func (r *Registry) LookupInheritedField(startClass, name string) (ClassMetaField, bool) {
	if r == nil {
		return ClassMetaField{}, false
	}

	visited := map[string]bool{}

	for cur := startClass; cur != ""; {
		if visited[cur] {
			return ClassMetaField{}, false
		}

		visited[cur] = true
		meta, ok := r.classMeta[cur]

		if !ok {
			return ClassMetaField{}, false
		}

		for _, fld := range meta.Fields {
			if fld.Name == name {
				return fld, true
			}
		}

		cur = meta.Parent
	}

	return ClassMetaField{}, false
}

// HasTransitiveFinalize reports whether the named class — or any
// ancestor in its IDL inheritance chain — declares an IDL `finalize()`
// method. Used by the POD-dtor emit (which calls `finalize();` when
// any ancestor in the chain has the method).
//
// The chain walk uses unqualified parent names from `ClassMeta`. Stops
// walking when the chain reaches a class the registry doesn't know
// (e.g. `ManagedObject` if engine3 wasn't scanned — typical for the
// hand-curated test fixtures, which is fine: those don't trigger
// transitive finalize anyway).
func (r *Registry) HasTransitiveFinalize(name string) bool {
	if r == nil {
		return false
	}

	visited := map[string]bool{}

	for cur := name; cur != ""; {
		if visited[cur] {
			return false
		}

		visited[cur] = true
		meta, ok := r.classMeta[cur]

		if !ok {
			return false
		}

		if meta.DeclaresFinalize {
			return true
		}

		cur = meta.Parent
	}

	return false
}

// MockMethodChain returns the ordered list of `@mock`-annotated methods
// visible to `class Mock<className>`: the class's own @mock methods
// first (source order), then its parent's, then grandparent's, etc.
//
// Walking stops at the first ancestor the registry doesn't know — e.g.
// `ManagedObject` when only `-sd` was scanned. That's intentional: any
// chain past the known set has no @mock methods to contribute anyway
// (you'd have to have parsed those IDLs to know).
//
// Returns nil when the class isn't in the registry.
func (r *Registry) MockMethodChain(className string) []Method {
	if r == nil || className == "" {
		return nil
	}

	var out []Method
	visited := map[string]bool{}

	for cur := className; cur != ""; {
		if visited[cur] {
			break
		}

		visited[cur] = true
		meta, ok := r.classMeta[cur]

		if !ok {
			break
		}

		out = append(out, meta.MockMethods...)
		cur = meta.Parent
	}

	return out
}

// LoadExternalHeadersFromDir scans dir recursively for plain `.h` files
// and records them in the `externalHeaders` bucket — separate from the
// IDL class buckets. These headers come from the `-cp` classpath
// (engine3 source); the JAR uses them only for "is this name a known
// type?" lookups (driving the body-rewriter's `Class.X → Class::X`
// pass) and for include-resolution. They are NOT forward-declared and
// NOT wrapped in `Reference<>` / `ManagedReference<>`.
//
// Order: call AFTER `LoadFromDir`, so .idl-backed engine3 classes
// (Observable, Observer, ManagedObject) are categorised as IDL first
// and skipped here.
func (r *Registry) LoadExternalHeadersFromDir(dir string) error {
	if r.externalHeaders == nil {
		r.externalHeaders = map[string]bool{}
	}

	return filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			if d.Name() == "autogen" {
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(p, ".h") {
			return nil
		}

		rel, err := filepath.Rel(dir, p)

		if err != nil {
			return nil
		}

		qname := strings.ReplaceAll(strings.TrimSuffix(rel, ".h"), "/", ".")

		if r.IsIDLClass(qname) {
			return nil
		}

		r.externalHeaders[qname] = true

		return nil
	})
}

// KnownShortNames returns the set of unqualified class names the
// registry knows about — IDL classes plus external `-cp` headers. Used
// by the body rewriter to identify `Class.X → Class::X` static-call
// candidates beyond the IDL author's explicit `import` / `include`
// directives. (Engine3's `Logger`, `System`, etc. typically aren't
// explicitly imported but the body still references them.)
//
// The set is built once and reused until the registry grows; callers
// must treat it as read-only.
func (r *Registry) KnownShortNames() map[string]bool {
	if r == nil {
		return nil
	}

	// Entries are only ever added, so the two map sizes identify the
	// contents the cached set was built from.
	size := [2]int{len(r.idlClasses), len(r.externalHeaders)}

	if r.shortNames != nil && r.shortNamesSize == size {
		return r.shortNames
	}

	seen := make(map[string]bool, size[0]+size[1])

	for _, classes := range []map[string]bool{r.idlClasses, r.externalHeaders} {
		for q := range classes {
			seen[q[strings.LastIndex(q, ".")+1:]] = true
		}
	}

	r.shortNames, r.shortNamesSize = seen, size

	return seen
}

// LoadHeadersFromDir scans dir recursively for plain `.h` files and
// registers each as a forward-decl-only IDL class (`AddNoPOD`). The
// JAR uses this same lookup to resolve `import system.util.Vector;`
// against `system/util/Vector.h` — the header acts as a "this type
// exists" marker for non-IDL utility classes.
//
// Order: call this AFTER `LoadFromDir`, so .idl-backed classes win
// over .h-only ones. The autogen output dir (if present) is skipped
// to avoid registering generated headers.
func (r *Registry) LoadHeadersFromDir(dir string) error {
	return filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			// Skip autogen output trees so we don't register generated
			// headers as if they were primary class definitions.
			if d.Name() == "autogen" {
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(p, ".h") {
			return nil
		}

		rel, err := filepath.Rel(dir, p)

		if err != nil {
			return nil
		}

		qname := strings.ReplaceAll(strings.TrimSuffix(rel, ".h"), "/", ".")

		// Skip if already registered (e.g. as a managed IDL class
		// via LoadFromDir). Otherwise add as forward-decl-only.
		if r.IsIDLClass(qname) {
			return nil
		}

		r.AddNoPOD(qname)

		return nil
	})
}

// LuaWrapperMethods returns the methods that get an entry in a `@lua`
// class's `Lua<Class>` wrapper, in source order. A method is wrapped
// when it is explicitly public, is not `@nonLua`, is not `finalize`,
// and is the first-declared method of its name (overloads share one
// wrapper). Mirrors LuaWrapperMachine.isLuaWrapper.
func LuaWrapperMethods(methods []Method) []Method {
	seen := map[string]bool{}

	var out []Method

	for _, m := range methods {
		primary := !seen[m.Name]
		seen[m.Name] = true

		if !primary || m.IsNonLua || m.Name == "finalize" || !m.IsPublic() {
			continue
		}

		out = append(out, m)
	}

	return out
}

// IsLuaClass reports whether the named class (unqualified) is a known
// IDL class carrying `@lua`.
func (r *Registry) IsLuaClass(name string) bool {
	if r == nil || name == "" {
		return false
	}

	return r.classMeta[name].IsLua
}

// LuaAncestor is one `@lua` class in an inheritance chain together with
// the method names its wrapper exposes.
type LuaAncestor struct {
	Name    string
	Methods []string
}

// LuaAncestors returns the `@lua` ancestors of className, root-most
// first, excluding className itself. Ancestors without `@lua` are
// skipped but do not end the walk.
func (r *Registry) LuaAncestors(className string) []LuaAncestor {
	if r == nil {
		return nil
	}

	var chain []LuaAncestor

	visited := map[string]bool{className: true}

	for cur := r.classMeta[className].Parent; cur != "" && !visited[cur]; {
		visited[cur] = true
		meta, ok := r.classMeta[cur]

		if !ok {
			break
		}

		if meta.IsLua {
			chain = append(chain, LuaAncestor{Name: cur, Methods: meta.LuaMethods})
		}

		cur = meta.Parent
	}

	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}

	return chain
}

// ParseError returns the error LoadFromDir hit when parsing the IDL
// file at path (as LoadFromDir saw it: the scanned dir joined with the
// file's relative path), or nil if it parsed.
func (r *Registry) ParseError(path string) error {
	if r == nil {
		return nil
	}

	return r.parseErrors[path]
}
