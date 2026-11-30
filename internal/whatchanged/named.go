package whatchanged

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"strconv"
	"strings"
)

// declString renders obj as it would appear in source, formatted as gofmt
// formats it: "func Open(path string) (*Client, error)", "type Options
// struct{ Timeout int }", "const Version = 1". go/types prints methods as
// "func (*T).M(...)"; this prints the conventional "func (r *T) M(...)"
// instead, adds the value of a constant, which is what a "value changed"
// message is about, and leaves the type off an untyped constant, which has
// none in source. A struct field is rendered as it is declared in its
// struct, "Timeout int", or its type alone when embedded; the struct's
// name is carried separately, see structOf. A struct or interface type
// leaves out its unexported fields and methods, which are not part of the
// API, and says it has them, as go doc does ("// Has unexported fields.").
func declString(obj types.Object, pkg *types.Package) string {
	// Qualify foreign types by package name, as source does ("apidiff.Report"
	// rather than "golang.org/x/exp/apidiff.Report").
	qual := func(p *types.Package) string {
		if p == pkg {
			return ""
		}
		return p.Name()
	}
	decl := types.ObjectString(obj, qual)
	switch o := obj.(type) {
	case *types.Const:
		if b, ok := o.Type().(*types.Basic); ok && b.Info()&types.IsUntyped != 0 {
			decl = "const " + o.Name()
		}
		decl += " = " + o.Val().String()
	case *types.Var:
		if o.IsField() {
			t := strings.TrimPrefix(gofmt("var _ "+types.TypeString(o.Type(), qual)), "var _ ")
			if o.Embedded() {
				return t
			}
			return o.Name() + " " + t
		}
	case *types.TypeName:
		// go/types prints a defined type as "type T[P any] " and then its
		// underlying type, which is the part exportedBody replaces.
		if under := types.TypeString(o.Type().Underlying(), qual); !o.IsAlias() && strings.HasSuffix(decl, under) {
			if body, ok := exportedBody(o.Type().Underlying(), qual); ok {
				decl = strings.TrimSuffix(decl, under) + body
			}
		}
	case *types.Func:
		if sig := o.Signature(); sig.Recv() != nil {
			recv := sig.Recv()
			name := ""
			if recv.Name() != "" && recv.Name() != "_" {
				name = recv.Name() + " "
			}
			decl = "func (" + name + types.TypeString(recv.Type(), qual) + ") " + o.Name() +
				strings.TrimPrefix(types.TypeString(sig, qual), "func")
		}
	}
	return gofmt(decl)
}

// exportedBody returns a struct type's exported fields, or an interface
// type's exported methods and the embedded types named by exported
// identifiers, one to a line and followed
// by the comment go doc gives them, "// Has unexported fields." or "// Has
// unexported methods.", and reports whether t had any unexported ones to
// leave out. A struct tag is given as a double-quoted literal, which gofmt
// then turns into its source form.
func exportedBody(t types.Type, qual types.Qualifier) (string, bool) {
	var lines []string
	hidden := false
	var kind, note string
	switch t := t.(type) {
	case *types.Struct:
		kind, note = "struct", "// Has unexported fields."
		for i := range t.NumFields() {
			f := t.Field(i)
			if !f.Exported() {
				hidden = true
				continue
			}
			line := types.TypeString(f.Type(), qual)
			if !f.Embedded() {
				line = f.Name() + " " + line
			}
			if tag := t.Tag(i); tag != "" {
				line += " " + strconv.Quote(tag)
			}
			lines = append(lines, line)
		}
	case *types.Interface:
		kind, note = "interface", "// Has unexported methods."
		for i := range t.NumEmbeddeds() {
			// An embedded interface named by an unexported identifier is
			// left out too, as go doc leaves it out.
			e := t.EmbeddedType(i)
			if named, ok := e.(interface{ Obj() *types.TypeName }); ok && !named.Obj().Exported() {
				hidden = true
				continue
			}
			lines = append(lines, types.TypeString(e, qual))
		}
		for i := range t.NumExplicitMethods() {
			m := t.ExplicitMethod(i)
			if !m.Exported() {
				hidden = true
				continue
			}
			lines = append(lines, m.Name()+strings.TrimPrefix(types.TypeString(m.Type(), qual), "func"))
		}
	default:
		return "", false
	}
	if !hidden {
		return "", false
	}
	return kind + " {\n" + strings.Join(append(lines, note), "\n") + "\n}", true
}

// gofmt formats a declaration as gofmt would: "struct{ Timeout int }"
// rather than go/types's "struct{Timeout int}", and a struct or interface
// with several members on several lines, indented with tabs. A struct tag,
// which go/types prints as a double-quoted literal, "json:\"bar\"", is
// given the backticks it has in source, `json:"bar"`, unless it contains
// a backtick itself. Comments are kept, as exportedBody adds one. A
// declaration the parser rejects is returned as it is.
func gofmt(decl string) string {
	const pkg = "package p\n\n"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", pkg+decl+"\n", parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		return decl
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if field, ok := n.(*ast.Field); ok && field.Tag != nil {
			if tag, err := strconv.Unquote(field.Tag.Value); err == nil && !strings.Contains(tag, "`") {
				field.Tag.Value = "`" + tag + "`"
			}
		}
		return true
	})
	var out bytes.Buffer
	if err := format.Node(&out, fset, f); err != nil {
		return decl
	}
	return strings.TrimSuffix(strings.TrimPrefix(out.String(), pkg), "\n")
}

// structOf returns the struct a field belongs to, "Config" for the field
// Config.Timeout, and "" for any other object. A generic struct's name
// comes without its type parameters, as lookupSymbol takes it.
func structOf(obj types.Object, sym string) string {
	v, ok := obj.(*types.Var)
	i := strings.LastIndex(sym, ".")
	if !ok || !v.IsField() || i < 0 {
		return ""
	}
	recv, _, _ := strings.Cut(sym[:i], "[")
	return recv
}

// lookupSymbol resolves the symbol forms apidiff emits: "Name", "T.M",
// "(*T).M" and "T.F" for a struct field. Package-level declarations,
// methods and fields are returned; anything else (a symbol qualified with
// another package, a "method set of" note) resolves to nil.
func lookupSymbol(pkg *types.Package, sym string) types.Object {
	var recv, name string
	ptr := false
	if rest, ok := strings.CutPrefix(sym, "(*"); ok {
		if recv, name, ok = strings.Cut(rest, ")."); !ok {
			return nil
		}
		ptr = true
	} else if i := strings.LastIndex(sym, "."); i >= 0 {
		recv, name = sym[:i], sym[i+1:]
	} else {
		name = sym
	}
	if recv == "" {
		return pkg.Scope().Lookup(name)
	}
	// Generic receivers render as "List[T]"; the type name is the part
	// before the type argument list.
	recv, _, _ = strings.Cut(recv, "[")
	tn, ok := pkg.Scope().Lookup(recv).(*types.TypeName)
	if !ok {
		return nil
	}
	t := tn.Type()
	if ptr {
		t = types.NewPointer(t)
	}
	obj, _, _ := types.LookupFieldOrMethod(t, true, pkg, name)
	switch obj.(type) {
	case *types.Func, *types.Var:
		return obj
	}
	return nil
}
