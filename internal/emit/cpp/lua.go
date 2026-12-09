package cpp

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/bholten/idlc-go/internal/parser"
	"github.com/bholten/idlc-go/internal/sema"
)

// The `Lua<Class>` wrapper is a port of the Java compiler's
// LuaWrapperMachine: same method filter, same inheritance wiring, same
// overload-dispatch tree, same lock guard. Where a comment cites a rule,
// the Java source is the authority.

// emitLuaHeader writes the `class Lua<Class>` wrapper declaration that
// is appended to the autogen header for `@lua`-annotated classes. The
// wrapper is consumed by `Luna<LuaX>::Register(L)` registration calls
// in hand-written code (DirectorManager.cpp). Layout:
//
//	class LuaFoo [: public LuaParent] {
//	public:
//	    static const char className[];
//	    static Luna<LuaFoo>::RegType Register[];
//
//	    LuaFoo(lua_State *L);
//	    virtual ~LuaFoo();
//
//	    int _setObject(lua_State *L);  // built-in
//	    int _getObject(lua_State *L);  // built-in
//	    int <method>(lua_State *L);     // one per wrapped IDL method
//	    ...
//
//	    Reference<Foo*> realObject;
//	};
//
// When the direct parent is itself `@lua`, the wrapper derives from the
// parent's wrapper so inherited methods stay callable from scripts.
func emitLuaHeader(w io.Writer, m *sema.Model) {
	if !m.Class.IsLua {
		return
	}

	c := m.Class

	if m.Registry.IsLuaClass(c.Base) {
		fmt.Fprintf(w, "class Lua%s : public Lua%s {\n", c.Name, c.Base)
	} else {
		fmt.Fprintf(w, "class Lua%s {\n", c.Name)
	}

	fmt.Fprintf(w, "public:\n")
	fmt.Fprintf(w, "\tstatic const char className[];\n")
	fmt.Fprintf(w, "\tstatic Luna<Lua%s>::RegType Register[];\n\n", c.Name)
	fmt.Fprintf(w, "\tLua%s(lua_State *L);\n", c.Name)
	fmt.Fprintf(w, "\tvirtual ~Lua%s();\n\n", c.Name)
	fmt.Fprintf(w, "\tint _setObject(lua_State *L);\n")
	fmt.Fprintf(w, "\tint _getObject(lua_State *L);\n")

	for _, meth := range sema.LuaWrapperMethods(c.Methods) {
		fmt.Fprintf(w, "\tint %s(lua_State *L);\n", meth.Name)
	}

	fmt.Fprintf(w, "\n\tReference<%s*> realObject;\n", c.Name)
	fmt.Fprintf(w, "};\n\n")
}

// emitLuaSource writes the out-of-line definitions for the `Lua<Class>`
// wrapper: the className constant, Register array, ctor/dtor, the two
// built-in `_setObject`/`_getObject`, then one body per wrapped method.
// Inserted between Helper and POD source sections.
func emitLuaSource(w io.Writer, m *sema.Model) {
	if !m.Class.IsLua {
		return
	}

	c := m.Class

	fmt.Fprintf(w, "const char Lua%s::className[] = \"Lua%s\";\n\n", c.Name, c.Name)

	methods := sema.LuaWrapperMethods(c.Methods)

	fmt.Fprintf(w, "Luna<Lua%s>::RegType Lua%s::Register[] = {\n", c.Name, c.Name)

	// Every `@lua` ancestor contributes its wrapped methods, root first,
	// cast to this wrapper's member-pointer type. Luna only registers
	// what is in this table, so without these rows a script holding a
	// LuaChild could not call anything declared on the parent.
	for _, anc := range m.Registry.LuaAncestors(c.Name) {
		for _, name := range anc.Methods {
			fmt.Fprintf(w, "\t{ %q, (int (Lua%s::*)(lua_State*)) &Lua%s::%s },\n", name, c.Name, anc.Name, name)
		}
	}

	fmt.Fprintf(w, "\t{ \"_setObject\", &Lua%s::_setObject },\n", c.Name)
	fmt.Fprintf(w, "\t{ \"_getObject\", &Lua%s::_getObject },\n", c.Name)

	for _, meth := range methods {
		fmt.Fprintf(w, "\t{ %q, &Lua%s::%s },\n", meth.Name, c.Name, meth.Name)
	}

	fmt.Fprintf(w, "\t{ 0, 0 }\n")
	fmt.Fprintf(w, "};\n\n")

	if m.Registry.IsLuaClass(c.Base) {
		fmt.Fprintf(w, "Lua%s::Lua%s(lua_State *L) : Lua%s(L) {\n", c.Name, c.Name, c.Base)
	} else {
		fmt.Fprintf(w, "Lua%s::Lua%s(lua_State *L) {\n", c.Name, c.Name)
	}

	fmt.Fprintf(w, "\trealObject = static_cast<%s*>(lua_touserdata(L, 1));\n", c.Name)
	fmt.Fprintf(w, "}\n\n")

	fmt.Fprintf(w, "Lua%s::~Lua%s() {\n", c.Name, c.Name)
	fmt.Fprintf(w, "}\n\n")

	fmt.Fprintf(w, "int Lua%s::_setObject(lua_State* L) {\n", c.Name)
	fmt.Fprintf(w, "\trealObject = static_cast<%s*>(lua_touserdata(L, -1));\n\n", c.Name)
	fmt.Fprintf(w, "\treturn 0;\n")
	fmt.Fprintf(w, "}\n\n")

	fmt.Fprintf(w, "int Lua%s::_getObject(lua_State* L) {\n", c.Name)
	fmt.Fprintf(w, "\tlua_pushlightuserdata(L, realObject.get());\n\n")
	fmt.Fprintf(w, "\treturn 1;\n")
	fmt.Fprintf(w, "}\n\n")

	for _, meth := range methods {
		e := &luaEmitter{w: w, model: m, primary: meth}
		e.emitMethod()
	}
}

// luaEmitter writes one wrapper body. It mirrors the Java CPPMachine's
// indentation counter and its stack of "has an `if` already been opened
// in this block" flags, which is what turns a sequence of type checks
// into an `if … else if …` chain.
type luaEmitter struct {
	w       io.Writer
	model   *sema.Model
	primary sema.Method // first-declared overload; names the wrapper and the error messages
	indent  int
	ifOpen  []bool
}

// writeln writes s at the current indentation. An embedded newline is
// followed by the indentation as well, which is where the tab-only
// line after `int parameterCount …` comes from.
func (e *luaEmitter) writeln(s string) {
	ind := strings.Repeat("\t", e.indent)
	fmt.Fprintf(e.w, "%s%s\n", ind, strings.ReplaceAll(s, "\n", "\n"+ind))
}

func (e *luaEmitter) nextline() { fmt.Fprintln(e.w) }

func (e *luaEmitter) openIfBlock() { e.ifOpen = append(e.ifOpen, false) }

func (e *luaEmitter) closeIfBlock() {
	if len(e.ifOpen) > 0 {
		e.ifOpen = e.ifOpen[:len(e.ifOpen)-1]
	}
}

func (e *luaEmitter) openIf(expr string) {
	e.writeln("if (" + expr + ") {")
	e.indent++
}

// addIf opens `if (expr) {` the first time it is called in the current
// block and `} else if (expr) {` after that.
func (e *luaEmitter) addIf(expr string) {
	if len(e.ifOpen) == 0 {
		e.ifOpen = append(e.ifOpen, false)
	}

	top := len(e.ifOpen) - 1

	if !e.ifOpen[top] {
		e.openIf(expr)
	} else {
		e.indent--
		e.writeln("} else if (" + expr + ") {")
		e.indent++
	}

	e.ifOpen[top] = true
}

func (e *luaEmitter) addElse() {
	e.indent--
	e.writeln("} else {")
	e.indent++
}

func (e *luaEmitter) closeIf() {
	e.indent--
	e.writeln("}")
}

// emitMethod writes the wrapper for one method name. All overloads of
// that name share the wrapper; the dispatch tree picks one by looking
// at the Lua types on the stack, last argument first.
func (e *luaEmitter) emitMethod() {
	c := e.model.Class

	fmt.Fprintf(e.w, "int Lua%s::%s(lua_State *L) {\n", c.Name, e.primary.Name)
	e.indent = 1
	e.writeln("int parameterCount = lua_gettop(L) - 1;\n")

	var overloads []sema.Method

	for _, meth := range c.Methods {
		if meth.Name == e.primary.Name {
			overloads = append(overloads, meth)
		}
	}

	group := e.methodGroup(overloads, 0)
	parsed := 0

	for _, key := range group.keys() {
		parsed += len(group.byKey[key])
	}

	e.resolve(group, 0, parsed)

	e.writeln("return 0;")
	fmt.Fprintf(e.w, "}\n\n")
}

// resolve emits one level of the dispatch tree: a type check on the
// argument `depth` positions from the top of the stack for each distinct
// Lua type among the candidate overloads, recursing one argument deeper
// inside each branch. A branch that cannot be narrowed further calls its
// overload. Returns how many overloads were dispatched through a type
// check at this level.
func (e *luaEmitter) resolve(group *luaMethodGroup, depth int, parsed int) int {
	e.openIfBlock()

	processed := 0

	for _, key := range group.keys() {
		methods := group.byKey[key]

		if key == "void" {
			// A no-argument overload has nothing to check; it is called
			// inline, inside whatever branch is currently open.
			e.implement(methods[0], parsed == 1)
			continue
		}

		processed += len(methods)

		check := key

		if check == "integer" {
			check = "number"
		}

		e.addIf(fmt.Sprintf("lua_is%s(L, -%d)", check, depth+1))

		sub := e.methodGroup(methods, depth+1)

		if e.resolve(sub, depth+1, parsed) == 0 {
			e.implement(methods[0], parsed == 1)
		}
	}

	if processed > 0 {
		e.addElse()
		e.writeln(fmt.Sprintf("throw LuaCallbackException(L, \"invalid argument at %d for lua method '%s'\");", depth, e.luaSignature(e.primary)))
		e.closeIf()
	}

	e.closeIfBlock()

	return processed
}

// implement emits the arity check, argument marshalling and call for
// one overload. The "invalid argument count" throw is only attached
// when the method name has a single candidate; with several, a count
// mismatch falls through to the wrapper's trailing `return 0`.
func (e *luaEmitter) implement(meth sema.Method, throwOnCount bool) {
	e.openIfBlock()
	e.openIf(fmt.Sprintf("parameterCount == %d", len(meth.Params)))

	for i, p := range meth.Params {
		stack := len(meth.Params) - i
		ptype := luaParamType(p, e.model.Registry)

		if luaIsReferenced(p.IDLType, p.Dereferenced) {
			e.writeln(fmt.Sprintf("%s %s = static_cast<%s>(lua_touserdata(L, -%d));", ptype, p.Name, ptype, stack))
		} else {
			e.writeln(fmt.Sprintf("%s %s = lua_to%s(L, -%d);", ptype, p.Name, luaTypeName(p.IDLType, p.Dereferenced), stack))
		}
	}

	if len(meth.Params) > 0 {
		e.nextline()
	}

	e.call(meth)

	if throwOnCount {
		e.addElse()
		e.writeln(fmt.Sprintf("throw LuaCallbackException(L, \"invalid argument count \" + String::valueOf(parameterCount) + \" for lua method '%s'\");", e.luaSignature(meth)))
	}

	e.closeIf()
	e.closeIfBlock()
}

// call emits the `realObject->method(args)` line and the return push.
func (e *luaEmitter) call(meth sema.Method) {
	// `@preLocked` means the callee asserts that the caller already
	// holds the object's lock. A Lua script cannot take that lock, so
	// the wrapper takes it on the script's behalf.
	if meth.IsPreLocked {
		e.writeln("Locker _guard(realObject);")
		e.nextline()
	}

	args := make([]string, len(meth.Params))

	for i, p := range meth.Params {
		args[i] = p.Name
	}

	call := "realObject->" + meth.Name + "(" + strings.Join(args, ", ") + ")"

	// A weak-reference return has to be upgraded before it can be held
	// in a plain local.
	if meth.IsWeakReference || meth.Return.Name == "ManagedReference" || meth.Return.Name == "ManagedWeakReference" {
		call += ".get()"
	}

	if meth.IsVoid() {
		e.writeln(call + ";")
		e.nextline()
		e.writeln("return 0;")

		return
	}

	e.writeln(luaReturnType(meth, e.model.Registry) + " result = " + call + ";")
	e.nextline()

	switch {
	case luaIsReferenced(meth.Return, meth.IsDereferenced):
		e.writeln("if (result != NULL)")
		e.writeln("\tlua_pushlightuserdata(L, result);")
		e.writeln("else")
		e.writeln("\tlua_pushnil(L);")
	case meth.Return.Name == "string" || meth.Return.Name == "unicode":
		e.writeln("lua_pushstring(L, result.toCharArray());")
	default:
		e.writeln("lua_push" + luaTypeName(meth.Return, meth.IsDereferenced) + "(L, result);")
	}

	e.writeln("return 1;")
}

// luaSignature renders `Class:method(type, type)` for error messages.
// The method name is always the wrapper's; the parameter list is the
// given overload's.
func (e *luaEmitter) luaSignature(meth sema.Method) string {
	types := make([]string, len(meth.Params))

	for i, p := range meth.Params {
		types[i] = luaTypeName(p.IDLType, p.Dereferenced)
	}

	return e.model.Class.Name + ":" + e.primary.Name + "(" + strings.Join(types, ", ") + ")"
}

// luaMethodGroup buckets candidate overloads by the Lua type of one
// argument position.
type luaMethodGroup struct {
	byKey map[string][]sema.Method
	order []string // insertion order of keys
}

// luaKeyBucket is where each possible key lands in the Java compiler's
// 16-bucket HashMap<String, …>. The dispatch branches are emitted in
// that iteration order, and the order is observable: `lua_isstring` is
// true for numbers and `integer`/`number` both test `lua_isnumber`, so
// whichever branch comes first wins. Scripts have only ever run against
// this order, so it is preserved rather than "fixed".
var luaKeyBucket = map[string]int{
	"userdata": 1,
	"number":   1,
	"void":     3,
	"boolean":  3,
	"string":   4,
	"integer":  11,
}

// keys returns the group's keys in HashMap iteration order: by bucket,
// then by insertion within a bucket.
func (g *luaMethodGroup) keys() []string {
	out := append([]string(nil), g.order...)

	sort.SliceStable(out, func(i, j int) bool {
		return luaKeyBucket[out[i]] < luaKeyBucket[out[j]]
	})

	return out
}

func (g *luaMethodGroup) put(key string, meth sema.Method) {
	if _, ok := g.byKey[key]; !ok {
		g.order = append(g.order, key)
	}

	g.byKey[key] = append(g.byKey[key], meth)
}

// methodGroup keys each overload by the Lua type of the argument
// `depth` positions from the end of its parameter list. Overloads that
// have run out of parameters drop out. An overload with a parameter the
// bridge cannot marshal — a generic type, or a class passed by value —
// is skipped altogether, which leaves its wrapper body empty.
func (e *luaEmitter) methodGroup(methods []sema.Method, depth int) *luaMethodGroup {
	g := &luaMethodGroup{byKey: map[string][]sema.Method{}}

	for _, meth := range methods {
		if luaHasUnmarshallableParam(meth.Params) {
			continue
		}

		if depth == 0 && len(meth.Params) == 0 {
			g.put("void", meth)
			continue
		}

		idx := len(meth.Params) - depth - 1

		if idx >= 0 {
			p := meth.Params[idx]
			g.put(luaTypeName(p.IDLType, p.Dereferenced), meth)
		}
	}

	return g
}

// luaIsClass reports whether an IDL type is a class type (as opposed
// to a primitive, string or void).
func luaIsClass(t parser.Type) bool {
	switch t.Name {
	case "void", "string", "unicode":
		return false
	}

	return !sema.IsPrimitive(t.Name)
}

// luaIsReferenced reports whether a value of this type is held by
// pointer: a class type that is not `@dereferenced`. These cross the
// bridge as light userdata.
func luaIsReferenced(t parser.Type, dereferenced bool) bool {
	return luaIsClass(t) && !dereferenced
}

// luaTypeName returns the Lua-side type name for a parameter or return
// value. It names the `lua_is…`/`lua_to…`/`lua_push…` function family
// and appears in error-message signatures. Anything that is not a
// pointer, a 32/64-bit integer, a boolean, a float or a string falls
// back to `integer` (short, byte, by-value classes).
func luaTypeName(t parser.Type, dereferenced bool) string {
	if luaIsReferenced(t, dereferenced) {
		return "userdata"
	}

	switch t.Name {
	case "boolean":
		return "boolean"
	case "float", "double":
		return "number"
	case "string", "unicode":
		return "string"
	}

	return "integer"
}

// luaParamType returns the C++ type of the local a parameter is
// marshalled into: the parameter's declared type with any reference
// stripped (`const String&` → `const String`).
func luaParamType(p sema.Param, reg *sema.Registry) string {
	decl := strings.TrimSuffix(paramDecl(p, reg), " "+p.Name)

	return strings.ReplaceAll(decl, "&", "")
}

// luaReturnType returns the C++ type of the `result` local: the
// method's bare return type, without any Reference<> wrapper.
func luaReturnType(meth sema.Method, reg *sema.Registry) string {
	if meth.IsDereferenced {
		return maybeConst(meth.IsFinal, sema.CppRenderMethodType(meth.Return, reg))
	}

	return maybeConst(meth.IsFinal, returnDecl(meth.Return, reg))
}

// luaHasUnmarshallableParam reports whether any parameter has a type
// the Lua bridge cannot marshal: a generic (e.g. `Vector<string>`) or a
// class passed by value.
func luaHasUnmarshallableParam(params []sema.Param) bool {
	for _, p := range params {
		if p.IDLType.Generics != "" || (luaIsClass(p.IDLType) && p.Dereferenced) {
			return true
		}
	}

	return false
}
