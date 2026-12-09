package cpp

import (
	"fmt"
	"io"

	"github.com/bholten/idlc-go/internal/sema"
)

// emitImplWriteJSON writes FooImplementation::writeJSON, gated on @json.
// Root classes don't call a parent writeJSON and append a top-level
// `j["_className"] = _className;` line; non-root classes call parent
// first and only emit the per-class object.
//
// The per-class object is assigned into `j` whenever the class declares
// any member at all — transient fields and constants count, even though
// they contribute no keys (ImplementationMachine.java gates on
// `!members.isEmpty()`). Only a class with zero members (engine3's
// Facade) leaves `thisObject` unassigned.
func emitImplWriteJSON(w io.Writer, c sema.Class) {
	fmt.Fprintf(w, "void %s::writeJSON(nlohmann::json& j) {\n", c.ImplName)

	if !c.IsRoot() {
		fmt.Fprintf(w, "\t%s::writeJSON(j);\n\n", c.ImplBase())
	}

	fmt.Fprintf(w, "\tnlohmann::json thisObject = nlohmann::json::object();\n")

	fields := serializableFields(c)

	for _, f := range fields {
		fmt.Fprintf(w, "\tthisObject[%q] = %s;\n\n", f.Name, f.Name)
	}

	if len(c.Fields) > 0 {
		fmt.Fprintf(w, "\tj[%q] = thisObject;\n", c.Name)
	}

	if c.IsRoot() {
		fmt.Fprintf(w, "\tj[\"_className\"] = _className;\n")
	}

	fmt.Fprintf(w, "}\n\n")
}

// emitPODWriteJSON writes FooPOD::writeJSON, gated on @json. POD field
// access is guarded by `if (field)` and emits `field.value()`. Root
// behavior mirrors emitImplWriteJSON, including the "any member" gate on
// the `j[ClassName] = thisObject;` line.
func emitPODWriteJSON(w io.Writer, c sema.Class) {
	fmt.Fprintf(w, "void %s::writeJSON(nlohmann::json& j) {\n", c.POD)

	if !c.IsRoot() {
		fmt.Fprintf(w, "\t%s::writeJSON(j);\n\n", c.PODBase())
	}

	fmt.Fprintf(w, "\tnlohmann::json thisObject = nlohmann::json::object();\n")

	fields := serializableFields(c)

	for _, f := range fields {
		fmt.Fprintf(w, "\tif (%s)\n", f.Name)
		fmt.Fprintf(w, "\t\tthisObject[%q] = %s.value();\n\n", f.Name, f.Name)
	}

	if len(c.Fields) > 0 {
		fmt.Fprintf(w, "\tj[%q] = thisObject;\n", c.Name)
	}

	if c.IsRoot() {
		fmt.Fprintf(w, "\tj[\"_className\"] = _className;\n")
	}

	fmt.Fprintf(w, "}\n")
}
