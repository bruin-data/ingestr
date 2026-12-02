package omnigraph

import (
	"fmt"
	"strconv"
	"strings"
)

// Column names ingestr uses for the endpoints of an edge table. Omnigraph
// reserves a leading underscore, so they cannot collide with a property.
const (
	EdgeFrom = "_from"
	EdgeTo   = "_to"
)

type Kind string

const (
	KString   Kind = "String"
	KBool     Kind = "Bool"
	KI32      Kind = "I32"
	KI64      Kind = "I64"
	KU32      Kind = "U32"
	KU64      Kind = "U64"
	KF32      Kind = "F32"
	KF64      Kind = "F64"
	KDate     Kind = "Date"
	KDateTime Kind = "DateTime"
	KVector   Kind = "Vector"
	KBlob     Kind = "Blob"
	KEnum     Kind = "enum"
	KList     Kind = "list"
)

type PropType struct {
	Kind  Kind
	Dim   int
	Elem  *PropType
	Enums []string
}

func (t PropType) String() string {
	switch t.Kind {
	case KVector:
		return fmt.Sprintf("Vector(%d)", t.Dim)
	case KList:
		return "[" + t.Elem.String() + "]"
	case KEnum:
		return "enum(" + strings.Join(t.Enums, ", ") + ")"
	}
	return string(t.Kind)
}

type Property struct {
	Name     string
	Type     PropType
	Nullable bool
}

type Type struct {
	Name   string
	IsEdge bool
	From   string
	To     string
	Props  []Property
	// Key lists the @key members; an edge key names @src and @dst.
	Key []string
}

func (t *Type) Prop(name string) (Property, bool) {
	for _, p := range t.Props {
		if p.Name == name {
			return p, true
		}
	}
	return Property{}, false
}

// KeyProps returns the key members that are user properties.
func (t *Type) KeyProps() []string {
	var out []string
	for _, k := range t.Key {
		if k != "@src" && k != "@dst" {
			out = append(out, k)
		}
	}
	return out
}

// Keyed reports whether an entity's id derives from its key. A keyed edge
// must name both endpoints in its key.
func (t *Type) Keyed() bool {
	if len(t.Key) == 0 {
		return false
	}
	if !t.IsEdge {
		return true
	}
	var src, dst bool
	for _, k := range t.Key {
		src = src || k == "@src"
		dst = dst || k == "@dst"
	}
	return src && dst
}

type Schema struct {
	Types map[string]*Type
	Order []string
}

func (s *Schema) Lookup(name string) (*Type, error) {
	if t, ok := s.Types[name]; ok {
		return t, nil
	}
	for n, t := range s.Types {
		if strings.EqualFold(n, name) {
			return t, nil
		}
	}
	return nil, fmt.Errorf("type %q is not declared in the graph schema (declared: %s); Omnigraph needs the schema applied before a load", name, strings.Join(s.Order, ", "))
}

// ParseSchema reads the .pg source returned by GET /schema.
func ParseSchema(src string) (*Schema, error) {
	toks := stripComments(src)
	p := &parser{s: toks}
	sch := &Schema{Types: map[string]*Type{}}
	ifaces := map[string][]Property{}
	for {
		p.skipSpace()
		if p.eof() {
			return sch, nil
		}
		kw := p.ident()
		switch kw {
		case "interface":
			name := p.ident()
			body, err := p.block()
			if err != nil {
				return nil, err
			}
			props, _, err := parseBody(body)
			if err != nil {
				return nil, fmt.Errorf("interface %s: %w", name, err)
			}
			ifaces[name] = props
		case "node":
			name := p.ident()
			var impls []string
			p.skipSpace()
			if p.peekWord("implements") {
				p.ident()
				for {
					impls = append(impls, p.ident())
					p.skipSpace()
					if !p.eat(',') {
						break
					}
				}
			}
			body, err := p.block()
			if err != nil {
				return nil, err
			}
			props, key, err := parseBody(body)
			if err != nil {
				return nil, fmt.Errorf("node %s: %w", name, err)
			}
			var all []Property
			for _, i := range impls {
				all = append(all, ifaces[i]...)
			}
			sch.add(&Type{Name: name, Props: append(all, props...), Key: key})
		case "edge":
			name := p.ident()
			p.skipSpace()
			if !p.eat(':') {
				return nil, fmt.Errorf("edge %s: expected ':'", name)
			}
			from := p.ident()
			p.skipSpace()
			if !p.eat('-') || !p.eat('>') {
				return nil, fmt.Errorf("edge %s: expected '->'", name)
			}
			to := p.ident()
			p.skipUntil('{')
			body, err := p.block()
			if err != nil {
				return nil, err
			}
			props, key, err := parseBody(body)
			if err != nil {
				return nil, fmt.Errorf("edge %s: %w", name, err)
			}
			sch.add(&Type{Name: name, IsEdge: true, From: from, To: to, Props: props, Key: key})
		case "":
			return nil, fmt.Errorf("unexpected character %q in schema", string(p.s[p.i]))
		default:
			return nil, fmt.Errorf("unexpected %q in schema", kw)
		}
	}
}

func (s *Schema) add(t *Type) {
	s.Types[t.Name] = t
	s.Order = append(s.Order, t.Name)
}

func stripComments(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '"':
			j := i + 1
			for j < len(s) && s[j] != '"' {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(s) {
				j = len(s) - 1
			}
			b.WriteString(s[i : j+1])
			i = j
		case strings.HasPrefix(s[i:], "//"):
			for i < len(s) && s[i] != '\n' {
				i++
			}
			b.WriteByte('\n')
		case strings.HasPrefix(s[i:], "/*"):
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return b.String()
			}
			i += end + 3
			b.WriteByte(' ')
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

type parser struct {
	s string
	i int
}

func (p *parser) eof() bool { return p.i >= len(p.s) }

func (p *parser) skipSpace() {
	for p.i < len(p.s) && strings.ContainsRune(" \t\r\n", rune(p.s[p.i])) {
		p.i++
	}
}

func (p *parser) eat(c byte) bool {
	if p.i < len(p.s) && p.s[p.i] == c {
		p.i++
		return true
	}
	return false
}

func (p *parser) peekWord(w string) bool {
	return strings.HasPrefix(p.s[p.i:], w) && (p.i+len(w) >= len(p.s) || !isIdent(p.s[p.i+len(w)]))
}

func isIdent(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func (p *parser) ident() string {
	p.skipSpace()
	st := p.i
	for p.i < len(p.s) && isIdent(p.s[p.i]) {
		p.i++
	}
	return p.s[st:p.i]
}

func (p *parser) skipUntil(c byte) {
	depth := 0
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case '(':
			depth++
		case ')':
			depth--
		case c:
			if depth <= 0 {
				return
			}
		}
		p.i++
	}
}

func (p *parser) block() (string, error) {
	p.skipSpace()
	if !p.eat('{') {
		return "", fmt.Errorf("expected '{' at offset %d", p.i)
	}
	st := p.i
	depth := 1
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case '"':
			p.i++
			for p.i < len(p.s) && p.s[p.i] != '"' {
				if p.s[p.i] == '\\' {
					p.i++
				}
				p.i++
			}
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				body := p.s[st:p.i]
				p.i++
				return body, nil
			}
		}
		p.i++
	}
	return "", fmt.Errorf("unterminated '{' block")
}

func splitStatements(body string) []string {
	var out []string
	depth := 0
	st := 0
	inStr := false
	for i := 0; i < len(body); i++ {
		c := body[i]
		switch {
		case inStr:
			if c == '\\' {
				i++
			} else if c == '"' {
				inStr = false
			}
		case c == '"':
			inStr = true
		case c == '(' || c == '[':
			depth++
		case c == ')' || c == ']':
			depth--
		case (c == '\n' || c == ';') && depth <= 0:
			if s := strings.TrimSpace(body[st:i]); s != "" {
				out = append(out, s)
			}
			st = i + 1
		}
	}
	if s := strings.TrimSpace(body[st:]); s != "" {
		out = append(out, s)
	}
	return out
}

func parseBody(body string) ([]Property, []string, error) {
	var props []Property
	var key []string
	for _, st := range splitStatements(body) {
		if strings.HasPrefix(st, "@") {
			name, args := annotation(st)
			if name == "key" {
				key = args
			}
			continue
		}
		colon := strings.IndexByte(st, ':')
		if colon < 0 {
			return nil, nil, fmt.Errorf("cannot read declaration %q", st)
		}
		name := strings.TrimSpace(st[:colon])
		rest := strings.TrimSpace(st[colon+1:])
		typ, after, err := parseType(rest)
		if err != nil {
			return nil, nil, fmt.Errorf("property %s: %w", name, err)
		}
		nullable := false
		after = strings.TrimSpace(after)
		if strings.HasPrefix(after, "?") {
			nullable = true
			after = strings.TrimSpace(after[1:])
		}
		for after != "" {
			if !strings.HasPrefix(after, "@") {
				return nil, nil, fmt.Errorf("property %s: unexpected %q", name, after)
			}
			an, args, rem := annotationPrefix(after)
			if an == "key" {
				key = []string{name}
				_ = args
			}
			after = strings.TrimSpace(rem)
		}
		props = append(props, Property{Name: name, Type: typ, Nullable: nullable})
	}
	return props, key, nil
}

func annotation(st string) (string, []string) {
	n, a, _ := annotationPrefix(st)
	return n, a
}

func annotationPrefix(s string) (name string, args []string, rest string) {
	i := 1
	for i < len(s) && (isIdent(s[i])) {
		i++
	}
	name = s[1:i]
	if i < len(s) && s[i] == '(' {
		depth, j, inStr := 0, i, false
		for ; j < len(s); j++ {
			c := s[j]
			if inStr {
				if c == '\\' {
					j++
				} else if c == '"' {
					inStr = false
				}
				continue
			}
			if c == '"' {
				inStr = true
			} else if c == '(' {
				depth++
			} else if c == ')' {
				depth--
				if depth == 0 {
					break
				}
			}
		}
		if j >= len(s) {
			j = len(s) - 1
		}
		for _, a := range strings.Split(s[i+1:j], ",") {
			if a = strings.TrimSpace(a); a != "" {
				args = append(args, a)
			}
		}
		return name, args, s[j+1:]
	}
	return name, nil, s[i:]
}

func parseType(s string) (PropType, string, error) {
	s = strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(s, "["):
		end := matching(s, 0, '[', ']')
		if end < 0 {
			return PropType{}, "", fmt.Errorf("unterminated list type")
		}
		elem, _, err := parseType(s[1:end])
		if err != nil {
			return PropType{}, "", err
		}
		return PropType{Kind: KList, Elem: &elem}, s[end+1:], nil
	case strings.HasPrefix(s, "enum("):
		end := matching(s, 4, '(', ')')
		if end < 0 {
			return PropType{}, "", fmt.Errorf("unterminated enum type")
		}
		var vals []string
		for _, v := range strings.Split(s[5:end], ",") {
			vals = append(vals, strings.Trim(strings.TrimSpace(v), `"`))
		}
		return PropType{Kind: KEnum, Enums: vals}, s[end+1:], nil
	case strings.HasPrefix(s, "Vector("):
		end := matching(s, 6, '(', ')')
		if end < 0 {
			return PropType{}, "", fmt.Errorf("unterminated Vector type")
		}
		n, err := strconv.Atoi(strings.TrimSpace(s[7:end]))
		if err != nil || n < 1 {
			return PropType{}, "", fmt.Errorf("bad Vector dimension %q", s[7:end])
		}
		return PropType{Kind: KVector, Dim: n}, s[end+1:], nil
	}
	i := 0
	for i < len(s) && isIdent(s[i]) {
		i++
	}
	k := Kind(s[:i])
	switch k {
	case KString, KBool, KI32, KI64, KU32, KU64, KF32, KF64, KDate, KDateTime, KBlob:
		return PropType{Kind: k}, s[i:], nil
	}
	return PropType{}, "", fmt.Errorf("unknown property type %q", s[:i])
}

func matching(s string, open int, o, c byte) int {
	depth := 0
	for i := open; i < len(s); i++ {
		if s[i] == o {
			depth++
		} else if s[i] == c {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}
