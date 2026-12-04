// Routes jsluice does not read: URLs built from named constants, values that
// reach a call through a variable, template literals, and the method and body
// keys of the call that sends them. The pass walks the tree once and emits
// records in jsluice's own format, with EXPR for every run-time part.
package main

import (
	"bytes"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/BishopFox/jsluice"
	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/javascript"
)

const placeholder = "EXPR"

// maxRouteBytes bounds a resolved URL; longer values are prose or data.
const maxRouteBytes = 2048

type route struct {
	url    string
	method string
	kind   string
	query  []string
	body   []string
}

func (r route) record() map[string]any {
	return map[string]any{"type": "endpoint", "url": r.url, "method": r.method, "kind": r.kind, "query_params": r.query, "body_params": r.body}
}

// covered reports a jsluice record that one of ours repeats with as much or
// more: same URL and call, its method if it has one, its keys.
func covered(extra []route, e *jsluice.URL) bool {
	for _, r := range extra {
		if r.url == e.URL && r.kind == e.Type && (e.Method == "" || e.Method == r.method) &&
			subset(e.QueryParams, r.query) && subset(e.BodyParams, r.body) {
			return true
		}
	}
	return false
}

func subset(a, b []string) bool {
	for _, x := range a {
		found := false
		for _, y := range b {
			if x == y {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// queryKeys lists the query parameter names of a URL, as jsluice does.
func queryKeys(raw string) []string {
	keys := []string{}
	if u, err := url.Parse(raw); err == nil {
		for k := range u.Query() {
			if k != placeholder {
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	return keys
}

type routeScanner struct {
	src     []byte
	strs    map[string]string
	objs    map[string]map[string]string
	dropped map[string]bool
	// used holds object values a resolved join consumed: such a value is a
	// route suffix, not a route of its own.
	used map[string]bool
	// sent holds the + chains and templates a call already reported.
	sent map[uintptr]bool
	out  []route
	seen map[string]bool
}

// resolution is a value read from the tree: its text, with EXPR for each
// part only known at run time, the number of named constants it used, and
// the object values among them.
type resolution struct {
	text    string
	consts  int
	members []string
}

func (r *resolution) add(o resolution) {
	if len(r.text) > maxRouteBytes {
		// Too long to be a route: stop copying a long chain.
		return
	}
	// A member behind an unknown prefix may be the whole route at run time
	// (base + "/api/x" with base ""): keep its bare literal then.
	if !strings.Contains(r.text, placeholder) {
		r.members = append(r.members, o.members...)
	}
	r.text += o.text
	r.consts += o.consts
}

func expr() resolution { return resolution{text: placeholder} }

// routes returns the extra endpoints of a script and the constant values
// that only appear joined to a prefix.
func routes(src []byte, root *sitter.Node) ([]route, map[string]bool) {
	s := &routeScanner{
		src:     src,
		strs:    map[string]string{},
		objs:    map[string]map[string]string{},
		dropped: map[string]bool{},
		used:    map[string]bool{},
		sent:    map[uintptr]bool{},
		seen:    map[string]bool{},
	}
	var calls, joins, templates, literals []*sitter.Node
	// inner holds the operands of + chains. tree-sitter finds a parent by
	// walking down from the root, so Parent() is avoided on hot paths.
	inner := map[uintptr]bool{}
	// The query runs in tree-sitter; only the nodes it captures cross into Go.
	qc := sitter.NewQueryCursor()
	defer qc.Close()
	qc.Exec(routeQuery, root)
	for {
		m, ok := qc.NextMatch()
		if !ok {
			break
		}
		for _, c := range m.Captures {
			n := c.Node
			switch routeQuery.CaptureNameForId(c.Index) {
			case "declarator":
				s.bind(n.ChildByFieldName("name"), n.ChildByFieldName("value"))
			case "assignment":
				s.bind(n.ChildByFieldName("left"), n.ChildByFieldName("right"))
			case "call":
				calls = append(calls, n)
			case "join":
				// Matched in Go: a field condition in the query keeps a
				// pending state per open node, quadratic on deep chains.
				if !isPlus(n) {
					continue
				}
				joins = append(joins, n)
				for _, side := range []string{"left", "right"} {
					if c := n.ChildByFieldName(side); c != nil {
						inner[c.ID()] = true
					}
				}
			case "template":
				templates = append(templates, n)
			case "string":
				literals = append(literals, n)
			}
		}
	}
	for _, n := range calls {
		s.call(n)
	}
	for _, n := range joins {
		if inner[n.ID()] || s.sent[n.ID()] {
			continue
		}
		r := s.resolve(n)
		if r.consts == 0 && !hasLiteral(n) {
			continue
		}
		s.literal(r)
	}
	for _, n := range templates {
		if !s.sent[n.ID()] && !inner[n.ID()] {
			s.literal(s.resolve(n))
		}
	}
	// Plain strings with named parameters: jsluice drops {id} and <id>.
	for _, n := range literals {
		raw := src[n.StartByte():n.EndByte()]
		if !bytes.ContainsAny(raw, "{<") {
			continue
		}
		text := jsluice.DecodeString(string(raw))
		if s.used[text] || !rePlaceholder.MatchString(text) || inner[n.ID()] {
			continue
		}
		s.literal(resolution{text: text})
	}
	return s.out, s.used
}

var routeQuery = func() *sitter.Query {
	q, err := sitter.NewQuery([]byte(`
(variable_declarator) @declarator
(assignment_expression) @assignment
(call_expression) @call
(binary_expression) @join
(template_string) @template
(string) @string`), javascript.GetLanguage())
	if err != nil {
		panic(err)
	}
	return q
}()

func isPlus(n *sitter.Node) bool {
	if n == nil || n.Type() != "binary_expression" {
		return false
	}
	op := n.ChildByFieldName("operator")
	return op != nil && op.Type() == "+"
}

// hasLiteral reports a + chain with a string part: "/users/" + id.
func hasLiteral(n *sitter.Node) bool {
	switch n.Type() {
	case "string", "template_string":
		return true
	case "parenthesized_expression":
		return n.NamedChildCount() > 0 && hasLiteral(n.NamedChild(0))
	case "binary_expression":
		return isPlus(n) && (hasLiteral(n.ChildByFieldName("left")) || hasLiteral(n.ChildByFieldName("right")))
	}
	return false
}

// bind records name = "value" and name = {KEY: "value", ...}. A name bound to
// anything else, or to two values, is dropped: a bundle reuses short names
// across modules.
func (s *routeScanner) bind(name, value *sitter.Node) {
	if name == nil || value == nil || name.Type() != "identifier" {
		return
	}
	key := name.Content(s.src)
	if s.dropped[key] {
		return
	}
	drop := func() {
		delete(s.strs, key)
		delete(s.objs, key)
		s.dropped[key] = true
	}
	switch value.Type() {
	case "string":
		v := jsluice.DecodeString(value.Content(s.src))
		if old, ok := s.strs[key]; (ok && old != v) || s.objs[key] != nil {
			drop()
			return
		}
		s.strs[key] = v
	case "object":
		obj, ok := s.object(value)
		if !ok || len(obj) == 0 {
			drop()
			return
		}
		if _, seen := s.objs[key]; seen || s.strs[key] != "" {
			drop()
			return
		}
		s.objs[key] = obj
	default:
		drop()
	}
}

// object reads an object literal whose every value is a string.
func (s *routeScanner) object(n *sitter.Node) (map[string]string, bool) {
	obj := map[string]string{}
	for i := 0; i < int(n.NamedChildCount()); i++ {
		p := n.NamedChild(i)
		if p.Type() == "comment" {
			continue
		}
		if p.Type() != "pair" {
			return nil, false
		}
		k, v := p.ChildByFieldName("key"), p.ChildByFieldName("value")
		if k == nil || v == nil || v.Type() != "string" {
			return nil, false
		}
		obj[propertyName(s.src, k)] = jsluice.DecodeString(v.Content(s.src))
	}
	return obj, true
}

func propertyName(src []byte, k *sitter.Node) string {
	if k.Type() == "string" {
		return jsluice.DecodeString(k.Content(src))
	}
	return k.Content(src)
}

// resolve reads a value from the constants: strings, templates, + chains,
// names, and obj.KEY members. Anything else is EXPR.
func (s *routeScanner) resolve(n *sitter.Node) resolution {
	if n == nil {
		return expr()
	}
	switch n.Type() {
	case "string":
		return resolution{text: jsluice.DecodeString(n.Content(s.src))}
	case "template_string":
		return s.template(n)
	case "parenthesized_expression":
		if n.NamedChildCount() == 1 {
			return s.resolve(n.NamedChild(0))
		}
	case "binary_expression":
		if isPlus(n) {
			r := s.resolve(n.ChildByFieldName("left"))
			if len(r.text) > maxRouteBytes {
				return r
			}
			r.add(s.resolve(n.ChildByFieldName("right")))
			return r
		}
	case "identifier":
		name := n.Content(s.src)
		if v, ok := s.strs[name]; ok && !s.shadowed(n, name) {
			return resolution{text: v, consts: 1}
		}
	case "member_expression":
		obj, prop := n.ChildByFieldName("object"), n.ChildByFieldName("property")
		if obj != nil && prop != nil && obj.Type() == "identifier" {
			name := obj.Content(s.src)
			if v, ok := s.objs[name][prop.Content(s.src)]; ok && !s.shadowed(n, name) {
				return resolution{text: v, consts: 1, members: []string{v}}
			}
		}
	case "subscript_expression":
		obj, idx := n.ChildByFieldName("object"), n.ChildByFieldName("index")
		if obj != nil && idx != nil && obj.Type() == "identifier" && idx.Type() == "string" {
			name := obj.Content(s.src)
			if v, ok := s.objs[name][jsluice.DecodeString(idx.Content(s.src))]; ok && !s.shadowed(n, name) {
				return resolution{text: v, consts: 1, members: []string{v}}
			}
		}
	case "call_expression":
		// u.replace("<id>", id) keeps the route of u.
		if base := s.replaced(n); base != nil {
			return s.resolve(base)
		}
	}
	return expr()
}

// shadowed reports a name that a parameter of an enclosing function, or a
// catch clause, binds: there it is not the bundle's constant. Minified
// bundles reuse one-letter names in every scope.
func (s *routeScanner) shadowed(n *sitter.Node, name string) bool {
	for p, depth := n.Parent(), 0; p != nil && depth < 256; p, depth = p.Parent(), depth+1 {
		var params *sitter.Node
		switch p.Type() {
		case "function_declaration", "function", "function_expression", "arrow_function", "generator_function", "generator_function_declaration", "method_definition":
			params = p.ChildByFieldName("parameters")
			if params == nil {
				params = p.ChildByFieldName("parameter")
			}
		case "catch_clause":
			params = p.ChildByFieldName("parameter")
		default:
			continue
		}
		if params != nil && s.binds(params, name, 0) {
			return true
		}
	}
	return false
}

// binds reports a parameter list or pattern that declares name.
func (s *routeScanner) binds(n *sitter.Node, name string, depth int) bool {
	switch n.Type() {
	case "identifier", "shorthand_property_identifier_pattern":
		return n.Content(s.src) == name
	case "assignment_pattern", "object_assignment_pattern":
		if l := n.ChildByFieldName("left"); l != nil {
			return s.binds(l, name, depth+1)
		}
		return false
	case "pair_pattern":
		if v := n.ChildByFieldName("value"); v != nil {
			return s.binds(v, name, depth+1)
		}
		return false
	}
	if depth > 8 {
		return false
	}
	for i := 0; i < int(n.NamedChildCount()); i++ {
		if s.binds(n.NamedChild(i), name, depth+1) {
			return true
		}
	}
	return false
}

// template reads a template literal; each ${...} is resolved like a + part.
func (s *routeScanner) template(n *sitter.Node) resolution {
	var r resolution
	start, end := n.StartByte()+1, n.EndByte()-1
	pos := start
	for i := 0; i < int(n.NamedChildCount()); i++ {
		c := n.NamedChild(i)
		switch c.Type() {
		case "template_substitution":
			if len(r.text) > maxRouteBytes {
				return r
			}
			r.text += string(s.src[pos:c.StartByte()])
			if c.NamedChildCount() == 1 {
				r.add(s.resolve(c.NamedChild(0)))
			} else {
				r.add(expr())
			}
			pos = c.EndByte()
		case "escape_sequence":
			r.text += string(s.src[pos:c.StartByte()]) + strings.TrimPrefix(c.Content(s.src), `\`)
			pos = c.EndByte()
		}
	}
	if pos < end {
		r.text += string(s.src[pos:end])
	}
	return r
}

// replaced returns u for u.replace(...) and u.replaceAll(...), chained, or
// nil when n is no such call.
func (s *routeScanner) replaced(n *sitter.Node) *sitter.Node {
	if n == nil || n.Type() != "call_expression" {
		return nil
	}
	for n != nil && n.Type() == "call_expression" {
		f := n.ChildByFieldName("function")
		if f == nil || f.Type() != "member_expression" {
			return nil
		}
		p := f.ChildByFieldName("property")
		if p == nil {
			return nil
		}
		if name := p.Content(s.src); name != "replace" && name != "replaceAll" {
			return nil
		}
		n = f.ChildByFieldName("object")
	}
	return n
}

var httpMethods = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true, "OPTIONS": true}

// call reads the URL, method, and body keys of a request call:
// fetch(u, {method, body}), x.post(u, data), xhr.open("M", u),
// $.ajax({url, type, data}) and axios({url, method, data}).
func (s *routeScanner) call(n *sitter.Node) {
	f := n.ChildByFieldName("function")
	if f == nil {
		return
	}
	// Most calls are no request: decide from the callee's last name and the
	// first argument before reading anything else.
	name, prop := "", ""
	switch f.Type() {
	case "identifier":
		name = f.Content(s.src)
	case "member_expression":
		if p := f.ChildByFieldName("property"); p != nil {
			prop = p.Content(s.src)
			name = prop
		}
	}
	known := name == "fetch" || prop == "open" || (httpMethods[strings.ToUpper(prop)] && prop == strings.ToLower(prop))
	args := n.ChildByFieldName("arguments")
	if args == nil || args.Type() != "arguments" || args.NamedChildCount() == 0 {
		return
	}
	arg := func(i int) *sitter.Node {
		if i < int(args.NamedChildCount()) {
			return args.NamedChild(i)
		}
		return nil
	}
	if !known && arg(0).Type() != "object" {
		return
	}
	start, end := f.StartByte(), f.EndByte()
	if end-start > 64 {
		start = end - 64
	}
	callee := string(s.src[start:end])
	var target, init *sitter.Node
	method, kind := "", callee
	var body []string
	switch {
	case name == "fetch":
		target, init = arg(0), arg(1)
		kind, method = "fetch", "GET"
		if init != nil {
			// An init fetch takes as is, or a method it cannot read: unknown.
			method = ""
			if init.Type() == "object" {
				if m := field(s.src, init, "method"); m != nil {
					method = s.method(m)
				} else if !hasSpread(init) {
					method = "GET"
				}
				body = s.bodyKeys(field(s.src, init, "body"))
			}
		}
	case prop == "open" && arg(1) != nil:
		method = s.method(arg(0))
		if method == "" {
			return
		}
		target, kind = arg(1), "XMLHttpRequest.open"
	case httpMethods[strings.ToUpper(prop)] && prop == strings.ToLower(prop):
		target, method = arg(0), strings.ToUpper(prop)
		if method == "POST" || method == "PUT" || method == "PATCH" {
			body = s.bodyKeys(arg(1))
		}
	case arg(0).Type() == "object" && field(s.src, arg(0), "url") != nil:
		init = arg(0)
		target = field(s.src, init, "url")
		method = s.method(field(s.src, init, "method"))
		if method == "" {
			method = s.method(field(s.src, init, "type"))
		}
		body = s.bodyKeys(field(s.src, init, "data"))
		if body == nil {
			body = s.bodyKeys(field(s.src, init, "body"))
		}
	default:
		return
	}
	if target == nil {
		return
	}
	r := s.argument(n, target)
	if !s.accept(r, true) {
		return
	}
	s.mark(target)
	s.emit(r, method, kind, body)
}

// argument resolves the URL a call sends. A name declared just before the
// call is followed to its value: const e = prefix + routes.LOGIN; fetch(e).
func (s *routeScanner) argument(call, n *sitter.Node) resolution {
	base := n
	if b := s.replaced(n); b != nil {
		base = b
	}
	if base.Type() == "identifier" {
		if _, global := s.strs[base.Content(s.src)]; !global {
			if v := s.declared(call, base.Content(s.src)); v != nil {
				s.mark(v)
				return s.resolve(v)
			}
		}
	}
	return s.resolve(n)
}

// declared returns the value last given to name before the call, in the
// statements, declarations, and sequences that enclose it.
func (s *routeScanner) declared(call *sitter.Node, name string) *sitter.Node {
	child := call
	for depth := 0; depth < 32; depth++ {
		parent := child.Parent()
		if parent == nil {
			return nil
		}
		var found *sitter.Node
		steps := 0
		for sib := child.PrevNamedSibling(); sib != nil && steps < 64 && found == nil; sib = sib.PrevNamedSibling() {
			found = s.assigned(sib, name, 0)
			steps++
		}
		if found != nil {
			return found
		}
		switch parent.Type() {
		case "function_declaration", "function", "function_expression", "arrow_function", "generator_function", "generator_function_declaration", "method_definition", "program":
			// The name comes from outside the function; it may be a parameter.
			return nil
		}
		child = parent
	}
	return nil
}

// assigned returns the value a statement gives to name, the last one first.
func (s *routeScanner) assigned(n *sitter.Node, name string, depth int) *sitter.Node {
	if depth > 3 {
		return nil
	}
	switch n.Type() {
	case "variable_declarator":
		if id := n.ChildByFieldName("name"); id != nil && id.Type() == "identifier" && id.Content(s.src) == name {
			return n.ChildByFieldName("value")
		}
	case "assignment_expression":
		if id := n.ChildByFieldName("left"); id != nil && id.Type() == "identifier" && id.Content(s.src) == name {
			return n.ChildByFieldName("right")
		}
	case "lexical_declaration", "variable_declaration", "expression_statement", "sequence_expression":
		for i := int(n.NamedChildCount()) - 1; i >= 0; i-- {
			if v := s.assigned(n.NamedChild(i), name, depth+1); v != nil {
				return v
			}
		}
	}
	return nil
}

// mark records that a call reported a chain or template, so it is not
// reported again as a bare literal.
func (s *routeScanner) mark(n *sitter.Node) {
	for n != nil {
		switch n.Type() {
		case "binary_expression", "template_string":
			s.sent[n.ID()] = true
			return
		case "parenthesized_expression":
			n = n.NamedChild(0)
		case "call_expression":
			n = s.replaced(n)
		default:
			return
		}
	}
}

// field returns the value of key in an object literal; shorthand {method}
// gives the name itself.
func field(src []byte, obj *sitter.Node, key string) *sitter.Node {
	if obj == nil || obj.Type() != "object" {
		return nil
	}
	for i := 0; i < int(obj.NamedChildCount()); i++ {
		p := obj.NamedChild(i)
		switch p.Type() {
		case "pair":
			if k := p.ChildByFieldName("key"); k != nil && propertyName(src, k) == key {
				return p.ChildByFieldName("value")
			}
		case "shorthand_property_identifier":
			if p.Content(src) == key {
				return p
			}
		}
	}
	return nil
}

func hasSpread(obj *sitter.Node) bool {
	for i := 0; i < int(obj.NamedChildCount()); i++ {
		if obj.NamedChild(i).Type() == "spread_element" {
			return true
		}
	}
	return false
}

func (s *routeScanner) method(n *sitter.Node) string {
	if n == nil {
		return ""
	}
	var v string
	switch n.Type() {
	case "string":
		v = jsluice.DecodeString(n.Content(s.src))
	case "identifier", "shorthand_property_identifier":
		v = s.strs[n.Content(s.src)]
	default:
		return ""
	}
	v = strings.ToUpper(v)
	if httpMethods[v] {
		return v
	}
	return ""
}

// bodyKeys reads the top-level keys of an object literal sent as a body,
// directly or through JSON.stringify.
func (s *routeScanner) bodyKeys(n *sitter.Node) []string {
	if n == nil {
		return nil
	}
	if n.Type() == "call_expression" {
		f, args := n.ChildByFieldName("function"), n.ChildByFieldName("arguments")
		if f == nil || args == nil || f.Content(s.src) != "JSON.stringify" || args.NamedChildCount() == 0 {
			return nil
		}
		n = args.NamedChild(0)
	}
	if n.Type() != "object" {
		return nil
	}
	var keys []string
	for i := 0; i < int(n.NamedChildCount()); i++ {
		p := n.NamedChild(i)
		switch p.Type() {
		case "pair":
			if k := p.ChildByFieldName("key"); k != nil && k.Type() != "computed_property_name" {
				keys = append(keys, propertyName(s.src, k))
			}
		case "shorthand_property_identifier":
			keys = append(keys, p.Content(s.src))
		}
	}
	sort.Strings(keys)
	return compact(keys)
}

func compact(keys []string) []string {
	out := keys[:0]
	for i, k := range keys {
		if k != "" && (i == 0 || k != keys[i-1]) {
			out = append(out, k)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// literal reports a value no call sends: a route-like template or join.
func (s *routeScanner) literal(r resolution) {
	if s.accept(r, false) {
		s.emit(r, "", "stringLiteral", nil)
	}
}

// accept finishes a resolution and reports whether it looks like a route.
// At a request call, jsluice's own test is enough.
func (s *routeScanner) accept(r resolution, atCall bool) bool {
	if p := rePlaceholder.ReplaceAllString(r.text, placeholder); p != r.text {
		r.text = p
	}
	text := r.text
	if text == "" || len(text) > maxRouteBytes || strings.ReplaceAll(reNotLetter.ReplaceAllString(text, ""), placeholder, "") == "" {
		return false
	}
	ok := routeLike(text) || apiBelow(text) || (atCall && jsluice.MaybeURL(text))
	if ok {
		for _, m := range r.members {
			s.used[m] = true
		}
	}
	return ok
}

func (s *routeScanner) emit(r resolution, method, kind string, body []string) {
	text := rePlaceholder.ReplaceAllString(r.text, placeholder)
	key := method + "\x00" + kind + "\x00" + text + "\x00" + strings.Join(body, ",")
	if s.seen[key] {
		return
	}
	s.seen[key] = true
	if body == nil {
		body = []string{}
	}
	s.out = append(s.out, route{url: text, method: method, kind: kind, query: queryKeys(text), body: body})
}

var (
	reNotLetter   = regexp.MustCompile(`[^A-Za-z]`)
	rePlaceholder = regexp.MustCompile(`<[A-Za-z_]\w*>|\{[A-Za-z_]\w*\}`)
	reRouteChars  = regexp.MustCompile(`^[A-Za-z0-9_\-./~%:?=&+,;@!$*()\[\]#]+$`)
	reServerExt   = regexp.MustCompile(`(?i)\.(php|aspx?|jsp|jspx|do|action|cgi|pl|cfm|json|xml)(\?|$)`)
	reAPIish      = regexp.MustCompile(`^(api|rest|graphql|v\d+|ajax|service|services|rpc)(/|$)`)
	reMIME        = regexp.MustCompile(`^(application|text|image|audio|video|font|multipart|model|message)/[\w.+-]+$`)
	reDateLike    = regexp.MustCompile(`^[dmy]{1,4}/[dmy]{1,4}`)
)

// routeLike reports an absolute http(s) URL, a root-relative path, a
// relative path to a server page, or an API path. MIME types, date formats,
// and regular expression pieces are not routes.
func routeLike(s string) bool {
	if len(s) < 2 || !reRouteChars.MatchString(s) || reMIME.MatchString(s) || reDateLike.MatchString(s) {
		return false
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://"):
		u, err := url.Parse(s)
		return err == nil && u.Host != ""
	case strings.HasPrefix(s, "//"):
		return false
	case strings.HasPrefix(s, "/"):
		return len(s) > 1 && !strings.ContainsAny(s[:2], "*^$") && !strings.Contains(s, "//")
	case strings.HasPrefix(s, "#"):
		// Fragments are dropped from results: a hash route has no path.
		return false
	case strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../"):
		return strings.Contains(strings.TrimLeft(s, "./"), "/") || reServerExt.MatchString(s)
	}
	return reServerExt.MatchString(s) && !strings.Contains(s, "*") || reAPIish.MatchString(lower) && strings.Contains(s, "/")
}

// apiBelow reports a relative path with an API segment under a prefix, as a
// service prefix joined to a route gives: identity/api/auth/login.
func apiBelow(s string) bool {
	if !reRouteChars.MatchString(s) || strings.HasPrefix(s, "/") || strings.Contains(s, "://") {
		return false
	}
	parts := strings.Split(strings.ToLower(s), "/")
	for i := 1; i < len(parts)-1; i++ {
		if reAPIish.MatchString(parts[i] + "/") {
			return true
		}
	}
	return false
}
