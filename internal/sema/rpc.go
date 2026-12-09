package sema

import (
	"strings"

	"github.com/bholten/idlc-go/internal/parser"
)

// RPCEnumMangle returns the type suffix used in the RPC enum constant
// (e.g. "STRING" in `RPC_SETSTRING__STRING_`, "LONG" in
// `RPC_ADDPENDINGMESSAGE__LONG_`). Distinct from the wire-format
// mangle in WireMangle.
func RPCEnumMangle(t parser.Type) string {
	// Class types and types not in the table fall through to a simple
	// uppercase of the unqualified name.
	switch t.Name {
	case "string":
		return "STRING"
	case "unicode":
		return "UNICODESTRING"
	case "boolean":
		return "BOOL"
	case "byte", "unsigned byte":
		return "BYTE"
	case "short", "unsigned short":
		return "SHORT"
	case "int", "unsigned int":
		return "INT"
	case "long", "unsigned long":
		return "LONG"
	case "float":
		return "FLOAT"
	}

	// User class. Generics are ignored in the RPC enum suffix.
	return strings.ToUpper(lastQNamePart(t.Name))
}

// WireInsertMangle is like WireMangle but follows a JAR quirk for the
// adapter's `resp->insertXxx(_m_res)` calls: unsigned widths collapse
// to their signed names (Int / Long / Short) — but `int` itself keeps
// the "SignedInt" mangle. Other types match WireMangle.
//
// Source: ManagedObject.cpp's adapter cases for getLastCRCSave (unsigned
// int → insertInt) vs getPersistenceLevel (int → insertSignedInt),
// ChatRoom.cpp's getOwnerID (unsigned long → insertLong), and
// ZoneClientSession.cpp's getPort (unsigned short → insertShort).
func WireInsertMangle(t parser.Type) string {
	switch t.Name {
	case "unsigned int":
		return "Int"
	case "unsigned long":
		return "Long"
	case "unsigned short":
		return "Short"
	}

	return WireMangle(t)
}

// WireMangle returns the suffix used in DistributedMethod calls
// (addXParameter / getXParameter / executeWithXReturn / insertX).
func WireMangle(t parser.Type) string {
	switch t.Name {
	case "string":
		return "Ascii"
	case "unicode":
		return "Unicode"
	case "boolean":
		return "Boolean"
	case "byte", "unsigned byte":
		return "Byte"
	case "short":
		return "SignedShort"
	case "unsigned short":
		return "UnsignedShort"
	case "int":
		return "SignedInt"
	case "unsigned int":
		return "UnsignedInt"
	case "long":
		return "SignedLong"
	case "unsigned long":
		return "UnsignedLong"
	case "float":
		return "Float"
	}

	// User class types take the Object marshalling path.
	return "Object"
}

// WireIsByRef reports whether the wire-format get pattern uses a
// reference parameter — e.g. `String x; inv->getAsciiParameter(x);` —
// rather than a value return — `int x = inv->getSignedIntParameter();`.
//
// String/Unicode/Object are by-ref; primitives are by-value.
func WireIsByRef(t parser.Type) bool {
	switch t.Name {
	case "string", "unicode":
		return true
	}

	return !IsPrimitive(t.Name)
}

// rpcSymbol builds the full RPC enum constant name for a method.
func rpcSymbol(methodName string, params []Param) string {
	var b strings.Builder
	b.WriteString("RPC_")
	b.WriteString(strings.ToUpper(methodName))
	b.WriteString("__")

	for _, p := range params {
		b.WriteString(RPCEnumMangle(p.IDLType))
		b.WriteString("_")
	}

	return b.String()
}
