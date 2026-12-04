// Command wlx-gen generates dual-backend Go Wayland protocol bindings and
// InterfaceDesc metadata tables from Wayland XML specifications.
package main

import (
	"bytes"
	"encoding/xml"
	"flag"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type xmlProtocol struct {
	Name       string         `xml:"name,attr"`
	Interfaces []xmlInterface `xml:"interface"`
}

type xmlInterface struct {
	Name     string       `xml:"name,attr"`
	Version  uint32       `xml:"version,attr"`
	Requests []xmlMessage `xml:"request"`
	Events   []xmlMessage `xml:"event"`
	Enums    []xmlEnum    `xml:"enum"`
}

type xmlMessage struct {
	Name  string   `xml:"name,attr"`
	Type  string   `xml:"type,attr"`
	Since uint32   `xml:"since,attr"`
	Args  []xmlArg `xml:"arg"`
}

type xmlArg struct {
	Name      string `xml:"name,attr"`
	Type      string `xml:"type,attr"`
	Interface string `xml:"interface,attr"`
	AllowNull bool   `xml:"allow-null,attr"`
	Enum      string `xml:"enum,attr"`
}

type xmlEnum struct {
	Name     string     `xml:"name,attr"`
	Bitfield bool       `xml:"bitfield,attr"`
	Entries  []xmlEntry `xml:"entry"`
}

type xmlEntry struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
	Since uint32 `xml:"since,attr"`
}

type depSpec struct {
	importPath string
	pkgAlias   string
	strips     []string
	xmlPath    string
}

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

type ifaceRef struct {
	goType     string
	descExpr   string // e.g. "&SurfaceInterface" or "&core.SurfaceInterface"
	importPath string // empty for same package
	pkgAlias   string
}

func main() {
	var (
		xmlFlag   string
		pkgName   string
		outPath   string
		stripFlag string
		isCore    bool
		depFlags  multiFlag
	)
	flag.StringVar(&xmlFlag, "xml", "", "comma-separated list of Wayland XML files to generate")
	flag.StringVar(&pkgName, "pkg", "", "Go package name for generated code")
	flag.StringVar(&outPath, "out", "", "output Go file path")
	flag.StringVar(&stripFlag, "strip", "", "comma-separated interface name prefixes to strip (e.g. wl_,xdg_)")
	flag.BoolVar(&isCore, "core", false, "mark generated interfaces as IsCore=true (for wayland.xml)")
	flag.Var(&depFlags, "dep", "external protocol dependency as <importPath>:<stripPrefixes>:<xmlPath> (repeatable)")
	flag.Parse()

	if xmlFlag == "" || pkgName == "" || outPath == "" {
		fmt.Fprintln(os.Stderr, "usage: wlx-gen -xml <files> -pkg <pkg> -out <file.go> [-strip <prefixes>] [-core] [-dep <imp>:<strips>:<xml>]...")
		os.Exit(2)
	}

	strips := splitNonEmpty(stripFlag, ",")
	xmlFiles := splitNonEmpty(xmlFlag, ",")

	// Load dependency XMLs first so cross-package interface references resolve cleanly.
	refs := make(map[string]ifaceRef)
	for _, raw := range depFlags {
		dep, err := parseDepSpec(raw)
		if err != nil {
			fatalf("invalid -dep %q: %v", raw, err)
		}
		proto, err := readXML(dep.xmlPath)
		if err != nil {
			fatalf("read dep %s: %v", dep.xmlPath, err)
		}
		for _, iface := range proto.Interfaces {
			goName := goTypeName(iface.Name, dep.strips)
			refs[iface.Name] = ifaceRef{
				goType:     dep.pkgAlias + "." + goName,
				descExpr:   "&" + dep.pkgAlias + "." + goName + "Interface",
				importPath: dep.importPath,
				pkgAlias:   dep.pkgAlias,
			}
		}
	}

	var protos []xmlProtocol
	var allIfaces []xmlInterface
	for _, xf := range xmlFiles {
		p, err := readXML(xf)
		if err != nil {
			fatalf("read %s: %v", xf, err)
		}
		protos = append(protos, p)
		for _, iface := range p.Interfaces {
			goName := goTypeName(iface.Name, strips)
			refs[iface.Name] = ifaceRef{
				goType:   goName,
				descExpr: "&" + goName + "Interface",
			}
			allIfaces = append(allIfaces, iface)
		}
	}

	code, err := generate(pkgName, isCore, strips, protos, allIfaces, refs)
	if err != nil {
		fatalf("generate: %v", err)
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(outPath, code, 0o644); err != nil {
		fatalf("write %s: %v", outPath, err)
	}
}

func parseDepSpec(raw string) (depSpec, error) {
	parts := strings.SplitN(raw, ":", 3)
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return depSpec{}, fmt.Errorf("expected <importPath>:<stripPrefixes>:<xmlPath>")
	}
	imp := parts[0]
	alias := imp[strings.LastIndex(imp, "/")+1:]
	return depSpec{
		importPath: imp,
		pkgAlias:   alias,
		strips:     splitNonEmpty(parts[1], "+"),
		xmlPath:    parts[2],
	}, nil
}

func readXML(path string) (xmlProtocol, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return xmlProtocol{}, err
	}
	var p xmlProtocol
	if err := xml.Unmarshal(data, &p); err != nil {
		return xmlProtocol{}, err
	}
	return p, nil
}

func generate(pkgName string, isCore bool, strips []string, protos []xmlProtocol, ifaces []xmlInterface, refs map[string]ifaceRef) ([]byte, error) {
	usedImports := map[string]string{
		"github.com/ekesti/wlx": "wlx",
	}

	// Collect which dependency imports are actually referenced by these interfaces.
	for _, iface := range ifaces {
		for _, m := range append(append([]xmlMessage{}, iface.Requests...), iface.Events...) {
			for _, a := range m.Args {
				if a.Interface != "" {
					if r, ok := refs[a.Interface]; ok && r.importPath != "" {
						usedImports[r.importPath] = r.pkgAlias
					}
				}
			}
		}
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "// Code generated by wlx-gen; DO NOT EDIT.\n")
	var pNames []string
	for _, p := range protos {
		pNames = append(pNames, p.Name)
	}
	fmt.Fprintf(&buf, "// Protocols: %s\n\n", strings.Join(pNames, ", "))
	fmt.Fprintf(&buf, "package %s\n\n", pkgName)

	var impPaths []string
	for p := range usedImports {
		impPaths = append(impPaths, p)
	}
	sort.Strings(impPaths)
	buf.WriteString("import (\n")
	for _, p := range impPaths {
		fmt.Fprintf(&buf, "\t%q\n", p)
	}
	buf.WriteString(")\n\n")

	// Emit InterfaceDesc singletons first (no cyclic fields; populated in init()).
	for _, iface := range ifaces {
		goName := goTypeName(iface.Name, strips)
		fmt.Fprintf(&buf, "var %sInterface = wlx.InterfaceDesc{\n", goName)
		fmt.Fprintf(&buf, "\tName: %q,\n", iface.Name)
		fmt.Fprintf(&buf, "\tVersion: %d,\n", iface.Version)
		if isCore {
			buf.WriteString("\tIsCore: true,\n")
		}
		buf.WriteString("}\n\n")
	}

	// Populate Requests & Events in init() to avoid Go package initialization cycles.
	buf.WriteString("func init() {\n")
	for _, iface := range ifaces {
		goName := goTypeName(iface.Name, strips)
		if len(iface.Requests) > 0 {
			fmt.Fprintf(&buf, "\t%sInterface.Requests = []wlx.MsgDesc{\n", goName)
			for _, m := range iface.Requests {
				writeMsgDesc(&buf, m, refs)
			}
			buf.WriteString("\t}\n")
		}
		if len(iface.Events) > 0 {
			fmt.Fprintf(&buf, "\t%sInterface.Events = []wlx.MsgDesc{\n", goName)
			for _, m := range iface.Events {
				writeMsgDesc(&buf, m, refs)
			}
			buf.WriteString("\t}\n")
		}
	}
	buf.WriteString("}\n\n")

	// Emit typed wrapper structs, enums, request methods, and event listeners.
	for _, iface := range ifaces {
		goName := goTypeName(iface.Name, strips)

		// Enums (untyped constants so they work cleanly with both int32 and uint32 args).
		for _, en := range iface.Enums {
			enPrefix := goName + toPascal(en.Name)
			buf.WriteString("const (\n")
			for _, entry := range en.Entries {
				fmt.Fprintf(&buf, "\t%s%s = %s\n", enPrefix, toPascal(entry.Name), entry.Value)
			}
			buf.WriteString(")\n\n")
		}

		// Wrapper struct.
		fmt.Fprintf(&buf, "type %s struct {\n\twlx.Object\n}\n\n", goName)
		fmt.Fprintf(&buf, "func %sFromObject(o wlx.Object) %s { return %s{Object: o} }\n\n", goName, goName, goName)

		// Request methods.
		for opcode, req := range iface.Requests {
			if err := writeRequestMethod(&buf, goName, opcode, req, refs); err != nil {
				return nil, fmt.Errorf("%s.%s: %w", iface.Name, req.Name, err)
			}
		}

		// Event listener struct & SetListener.
		if len(iface.Events) > 0 {
			if err := writeEventListener(&buf, goName, iface.Events, refs); err != nil {
				return nil, fmt.Errorf("%s events: %w", iface.Name, err)
			}
		}
	}

	formatted, err := format.Source(buf.Bytes())
	if err != nil {
		return nil, fmt.Errorf("gofmt failed: %w\n--- source ---\n%s", err, buf.String())
	}
	return formatted, nil
}

type expandedMsg struct {
	signature    string
	types        []string
	args         []string
	nullable     []bool
	hasNullable  bool
	fdCount      int
	newIDIndex   int
	untypedNewID bool
}

func analyzeMsg(m xmlMessage, refs map[string]ifaceRef) expandedMsg {
	em := expandedMsg{newIDIndex: -1}
	var sig strings.Builder
	if m.Since > 1 {
		sig.WriteString(strconv.FormatUint(uint64(m.Since), 10))
	}

	for _, a := range m.Args {
		if a.AllowNull {
			sig.WriteByte('?')
		}
		switch a.Type {
		case "int":
			sig.WriteByte('i')
			em.args = append(em.args, "wlx.ArgInt")
			em.types = append(em.types, "nil")
			em.nullable = append(em.nullable, false)
		case "uint":
			sig.WriteByte('u')
			em.args = append(em.args, "wlx.ArgUint")
			em.types = append(em.types, "nil")
			em.nullable = append(em.nullable, false)
		case "fixed":
			sig.WriteByte('f')
			em.args = append(em.args, "wlx.ArgFixed")
			em.types = append(em.types, "nil")
			em.nullable = append(em.nullable, false)
		case "string":
			sig.WriteByte('s')
			em.args = append(em.args, "wlx.ArgString")
			em.types = append(em.types, "nil")
			em.nullable = append(em.nullable, a.AllowNull)
			if a.AllowNull {
				em.hasNullable = true
			}
		case "object":
			sig.WriteByte('o')
			em.args = append(em.args, "wlx.ArgObject")
			em.types = append(em.types, resolveDescExpr(a.Interface, refs))
			em.nullable = append(em.nullable, a.AllowNull)
			if a.AllowNull {
				em.hasNullable = true
			}
		case "array":
			sig.WriteByte('a')
			em.args = append(em.args, "wlx.ArgArray")
			em.types = append(em.types, "nil")
			em.nullable = append(em.nullable, a.AllowNull)
			if a.AllowNull {
				em.hasNullable = true
			}
		case "fd":
			sig.WriteByte('h')
			em.args = append(em.args, "wlx.ArgFD")
			em.types = append(em.types, "nil")
			em.nullable = append(em.nullable, false)
			em.fdCount++
		case "new_id":
			if a.Interface != "" {
				sig.WriteByte('n')
				em.newIDIndex = len(em.args)
				em.args = append(em.args, "wlx.ArgNewID")
				em.types = append(em.types, resolveDescExpr(a.Interface, refs))
				em.nullable = append(em.nullable, false)
			} else {
				// Untyped new_id expands to string, uint, new_id on the wire and in libwayland.
				sig.WriteString("sun")
				em.args = append(em.args, "wlx.ArgString", "wlx.ArgUint", "wlx.ArgNewID")
				em.types = append(em.types, "nil", "nil", "nil")
				em.nullable = append(em.nullable, false, false, false)
				em.newIDIndex = len(em.args) - 1
				em.untypedNewID = true
			}
		}
	}
	em.signature = sig.String()
	return em
}

func writeMsgDesc(buf *bytes.Buffer, m xmlMessage, refs map[string]ifaceRef) {
	em := analyzeMsg(m, refs)
	since := m.Since
	if since == 0 {
		since = 1
	}
	buf.WriteString("\t\t{\n")
	fmt.Fprintf(buf, "\t\t\tName: %q,\n", m.Name)
	fmt.Fprintf(buf, "\t\t\tSignature: %q,\n", em.signature)
	if len(em.types) > 0 {
		fmt.Fprintf(buf, "\t\t\tTypes: []*wlx.InterfaceDesc{%s},\n", strings.Join(em.types, ", "))
		fmt.Fprintf(buf, "\t\t\tArgs: []wlx.ArgKind{%s},\n", strings.Join(em.args, ", "))
	}
	if em.hasNullable {
		var bs []string
		for _, b := range em.nullable {
			if b {
				bs = append(bs, "true")
			} else {
				bs = append(bs, "false")
			}
		}
		fmt.Fprintf(buf, "\t\t\tNullable: []bool{%s},\n", strings.Join(bs, ", "))
	}
	fmt.Fprintf(buf, "\t\t\tSince: %d,\n", since)
	if m.Type == "destructor" {
		buf.WriteString("\t\t\tIsDestructor: true,\n")
	}
	if em.fdCount > 0 {
		fmt.Fprintf(buf, "\t\t\tFDCount: %d,\n", em.fdCount)
	}
	fmt.Fprintf(buf, "\t\t\tNewIDIndex: %d,\n", em.newIDIndex)
	if em.untypedNewID {
		buf.WriteString("\t\t\tUntypedNewID: true,\n")
	}
	buf.WriteString("\t\t},\n")
}

func writeRequestMethod(buf *bytes.Buffer, goName string, opcode int, req xmlMessage, refs map[string]ifaceRef) error {
	methodName := safeMethodName(toPascal(req.Name))

	var params []string
	var argExprs []string
	var newIDType string
	var newIDDesc string
	var hasNewID bool
	var untypedNewID bool

	for _, a := range req.Args {
		pName := safeParamName(a.Name)
		switch a.Type {
		case "int":
			params = append(params, pName+" int32")
			argExprs = append(argExprs, fmt.Sprintf("wlx.IntArg(%s)", pName))
		case "uint":
			params = append(params, pName+" uint32")
			argExprs = append(argExprs, fmt.Sprintf("wlx.UintArg(%s)", pName))
		case "fixed":
			params = append(params, pName+" wlx.Fixed")
			argExprs = append(argExprs, fmt.Sprintf("wlx.FixedArg(%s)", pName))
		case "string":
			if a.AllowNull {
				params = append(params, pName+" *string")
				argExprs = append(argExprs, fmt.Sprintf("wlx.OptStringArg(%s)", pName))
			} else {
				params = append(params, pName+" string")
				argExprs = append(argExprs, fmt.Sprintf("wlx.StringArg(%s)", pName))
			}
		case "object":
			objType := resolveGoType(a.Interface, refs)
			params = append(params, pName+" "+objType)
			if objType == "wlx.Object" {
				argExprs = append(argExprs, fmt.Sprintf("wlx.ObjectArg(%s)", pName))
			} else {
				argExprs = append(argExprs, fmt.Sprintf("wlx.ObjectArg(%s.Object)", pName))
			}
		case "array":
			params = append(params, pName+" []byte")
			argExprs = append(argExprs, fmt.Sprintf("wlx.ArrayArg(%s)", pName))
		case "fd":
			params = append(params, pName+" int")
			argExprs = append(argExprs, fmt.Sprintf("wlx.FDArg(%s)", pName))
		case "new_id":
			hasNewID = true
			if a.Interface != "" {
				newIDType = resolveGoType(a.Interface, refs)
				newIDDesc = resolveDescExpr(a.Interface, refs)
				argExprs = append(argExprs, "wlx.NewIDArg()")
			} else {
				untypedNewID = true
				newIDType = "wlx.Object"
				params = append(params, "iface *wlx.InterfaceDesc", "version uint32")
				argExprs = append(argExprs, "wlx.StringArg(iface.Name)", "wlx.UintArg(version)", "wlx.NewIDArg()")
			}
		default:
			return fmt.Errorf("unknown arg type %q", a.Type)
		}
	}

	flagsExpr := "wlx.MarshalFlags(0)"
	if req.Type == "destructor" {
		flagsExpr = "wlx.MarshalDestroy"
	}

	retSig := "error"
	if hasNewID {
		retSig = fmt.Sprintf("(%s, error)", newIDType)
	}

	fmt.Fprintf(buf, "func (p %s) %s(%s) %s {\n", goName, methodName, strings.Join(params, ", "), retSig)

	argsSlice := "nil"
	if len(argExprs) > 0 {
		fmt.Fprintf(buf, "\targs := [%d]wlx.Arg{%s}\n", len(argExprs), strings.Join(argExprs, ", "))
		argsSlice = "args[:]"
	}

	if !hasNewID {
		fmt.Fprintf(buf, "\t_, err := p.Marshal(%d, nil, 0, %s, %s)\n\treturn err\n}\n\n", opcode, flagsExpr, argsSlice)
		return nil
	}

	if untypedNewID {
		fmt.Fprintf(buf, "\treturn p.Marshal(%d, iface, version, %s, %s)\n}\n\n", opcode, flagsExpr, argsSlice)
		return nil
	}

	fmt.Fprintf(buf, "\tobj, err := p.Marshal(%d, %s, p.Version(), %s, %s)\n", opcode, newIDDesc, flagsExpr, argsSlice)
	fmt.Fprintf(buf, "\tif err != nil {\n\t\treturn %s{}, err\n\t}\n", newIDType)
	if newIDType == "wlx.Object" {
		buf.WriteString("\treturn obj, nil\n}\n\n")
	} else {
		fmt.Fprintf(buf, "\treturn %s{Object: obj}, nil\n}\n\n", newIDType)
	}
	return nil
}

func writeEventListener(buf *bytes.Buffer, goName string, events []xmlMessage, refs map[string]ifaceRef) error {
	fmt.Fprintf(buf, "type %sListener struct {\n", goName)
	for _, ev := range events {
		fieldName := toPascal(ev.Name)
		var params []string
		for _, a := range ev.Args {
			pName := safeParamName(a.Name)
			switch a.Type {
			case "int":
				params = append(params, pName+" int32")
			case "uint":
				params = append(params, pName+" uint32")
			case "fixed":
				params = append(params, pName+" wlx.Fixed")
			case "string":
				if a.AllowNull {
					params = append(params, pName+" *string")
				} else {
					params = append(params, pName+" string")
				}
			case "object", "new_id":
				params = append(params, pName+" "+resolveGoType(a.Interface, refs))
			case "array":
				params = append(params, pName+" []byte")
			case "fd":
				params = append(params, pName+" int")
			default:
				return fmt.Errorf("unknown event arg type %q", a.Type)
			}
		}
		fmt.Fprintf(buf, "\t%s func(%s)\n", fieldName, strings.Join(params, ", "))
	}
	buf.WriteString("}\n\n")

	fmt.Fprintf(buf, "func (p %s) SetListener(l %sListener) {\n", goName, goName)
	buf.WriteString("\tp.SetHandler(func(opcode uint16, args []wlx.Arg) {\n")
	buf.WriteString("\t\tswitch opcode {\n")
	for opcode, ev := range events {
		fieldName := toPascal(ev.Name)
		hasFD := false
		var callArgs []string
		for i, a := range ev.Args {
			switch a.Type {
			case "int":
				callArgs = append(callArgs, fmt.Sprintf("args[%d].Int()", i))
			case "uint":
				callArgs = append(callArgs, fmt.Sprintf("args[%d].Uint()", i))
			case "fixed":
				callArgs = append(callArgs, fmt.Sprintf("args[%d].Fixed()", i))
			case "string":
				if a.AllowNull {
					callArgs = append(callArgs, fmt.Sprintf("args[%d].OptString()", i))
				} else {
					callArgs = append(callArgs, fmt.Sprintf("args[%d].String()", i))
				}
			case "object", "new_id":
				t := resolveGoType(a.Interface, refs)
				if t == "wlx.Object" {
					callArgs = append(callArgs, fmt.Sprintf("args[%d].Obj", i))
				} else {
					callArgs = append(callArgs, fmt.Sprintf("%s{Object: args[%d].Obj}", t, i))
				}
			case "array":
				callArgs = append(callArgs, fmt.Sprintf("args[%d].Bytes", i))
			case "fd":
				hasFD = true
				callArgs = append(callArgs, fmt.Sprintf("args[%d].FD()", i))
			}
		}
		fmt.Fprintf(buf, "\t\tcase %d:\n", opcode)
		fmt.Fprintf(buf, "\t\t\tif l.%s != nil {\n", fieldName)
		fmt.Fprintf(buf, "\t\t\t\tl.%s(%s)\n", fieldName, strings.Join(callArgs, ", "))
		if hasFD {
			buf.WriteString("\t\t\t} else {\n\t\t\t\twlx.CloseArgFDs(args)\n\t\t\t}\n")
		} else {
			buf.WriteString("\t\t\t}\n")
		}
	}
	buf.WriteString("\t\tdefault:\n\t\t\twlx.CloseArgFDs(args)\n")
	buf.WriteString("\t\t}\n\t})\n}\n\n")
	return nil
}

func resolveGoType(ifaceName string, refs map[string]ifaceRef) string {
	if ifaceName == "" {
		return "wlx.Object"
	}
	if r, ok := refs[ifaceName]; ok {
		return r.goType
	}
	return "wlx.Object"
}

func resolveDescExpr(ifaceName string, refs map[string]ifaceRef) string {
	if ifaceName == "" {
		return "nil"
	}
	if r, ok := refs[ifaceName]; ok {
		return r.descExpr
	}
	return "nil"
}

func goTypeName(name string, strips []string) string {
	for _, p := range strips {
		if strings.HasPrefix(name, p) {
			name = strings.TrimPrefix(name, p)
			break
		}
	}
	return toPascal(name)
}

func toPascal(s string) string {
	var b strings.Builder
	for _, part := range strings.Split(s, "_") {
		if part == "" {
			continue
		}
		if part[0] >= 'a' && part[0] <= 'z' {
			b.WriteByte(part[0] - 'a' + 'A')
			b.WriteString(part[1:])
		} else {
			b.WriteString(part)
		}
	}
	return b.String()
}

var reservedParams = map[string]bool{
	"break": true, "case": true, "chan": true, "const": true, "continue": true,
	"default": true, "defer": true, "else": true, "fallthrough": true, "for": true,
	"func": true, "go": true, "goto": true, "if": true, "import": true,
	"interface": true, "map": true, "package": true, "range": true, "return": true,
	"select": true, "struct": true, "switch": true, "type": true, "var": true,
	"p": true, "args": true, "obj": true, "err": true, "wlx": true, "iface": true,
}

func safeParamName(s string) string {
	// Convert snake_case param to lowerCamelCase.
	parts := strings.Split(s, "_")
	var b strings.Builder
	for i, part := range parts {
		if part == "" {
			continue
		}
		if i == 0 {
			b.WriteString(part)
		} else if part[0] >= 'a' && part[0] <= 'z' {
			b.WriteByte(part[0] - 'a' + 'A')
			b.WriteString(part[1:])
		} else {
			b.WriteString(part)
		}
	}
	out := b.String()
	if reservedParams[out] {
		return out + "_"
	}
	return out
}

var reservedMethods = map[string]bool{
	"IsZero": true, "Conn": true, "Interface": true, "ID": true,
	"Version": true, "RawPtr": true, "SetHandler": true, "Marshal": true,
	"DestroyProxy": true, "SetListener": true,
}

func safeMethodName(s string) string {
	if reservedMethods[s] {
		return s + "Req"
	}
	return s
}

func splitNonEmpty(s, sep string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, sep) {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "wlx-gen: "+format+"\n", args...)
	os.Exit(1)
}
