package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

type record struct {
	Type   string   `json:"type"`
	URL    string   `json:"url"`
	Method string   `json:"method"`
	Kind   string   `json:"kind"`
	Query  []string `json:"query_params"`
	Body   []string `json:"body_params"`
}

// endpoints runs the worker on a script and keys its endpoints by method and URL.
func endpoints(t *testing.T, src string) map[string][]record {
	t.Helper()
	out, err := analyze([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]record{}
	for _, line := range bytes.Split(bytes.TrimSpace(out), []byte("\n")) {
		var r record
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		if r.Type == "endpoint" {
			got[r.Method+" "+r.URL] = append(got[r.Method+" "+r.URL], r)
		}
	}
	return got
}

func keys(m map[string][]record) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func want(t *testing.T, got map[string][]record, key, kind string, body ...string) {
	t.Helper()
	for _, r := range got[key] {
		if r.Kind == kind && slices.Equal(r.Body, append([]string{}, body...)) {
			return
		}
	}
	t.Errorf("missing %s (%s, body %v); got %v %+v", key, kind, body, keys(got), got[key])
}

func TestRoutesReadMethodsAndBodyKeys(t *testing.T) {
	got := endpoints(t, `
	// fetch('/commented/out')
	fetch('/api/orders', { method: 'POST', body: JSON.stringify({ productId: id, quantity: 1, meta: {a: 1} }) });
	axios.put("/api/users/" + id, {name: n});
	const x = new XMLHttpRequest(); x.open('DELETE', '/api/items/3');
	$.ajax({ url: 'search.php?q=1', type: 'POST', data: { term: t } });
	const t = `+"`/api/products/${id}/reviews`"+`;
	const mime = 'application/json', date = 'dd/mm/yyyy', re = '/^a*$/';
	axios({ url: '/api/axios', method: 'patch', data: { a, "b-c": 1 } });
	fetch('/api/form', { method: 'POST', body: { field: 1 } });
	`)
	want(t, got, "POST /api/orders", "fetch", "meta", "productId", "quantity")
	want(t, got, "PUT /api/users/EXPR", "axios.put", "name")
	want(t, got, "DELETE /api/items/3", "XMLHttpRequest.open")
	want(t, got, "POST search.php?q=1", "$.ajax", "term")
	want(t, got, " /api/products/EXPR/reviews", "stringLiteral")
	want(t, got, "PATCH /api/axios", "axios", "a", "b-c")
	want(t, got, "POST /api/form", "fetch", "field")
	for _, k := range []string{" application/json", " dd/mm/yyyy", " /^a*$/", " /commented/out"} {
		if _, ok := got[k]; ok {
			t.Errorf("%q is no route", k)
		}
	}
	// jsluice's own fetch record, with the method but no body, is covered.
	for _, r := range got["POST /api/orders"] {
		if r.Kind == "fetch" && len(r.Body) == 0 {
			t.Errorf("a covered jsluice record was kept: %+v", r)
		}
	}
}

func TestRoutesReadPastRegexLiteralsAndNestedTemplates(t *testing.T) {
	got := endpoints(t, "const q = s.replace(/[\"']/g, \"\"), r = x / 2 / y;\n"+
		"const m = `a ${b ? `c ${d}` : \"}\"} e`;\n"+
		"if (/^'$/.test(v)) go();\n"+
		"const n = `/api/nested/${a ? `${b}/x` : \"}\"}/end`;\n"+
		"fetch('/api/after', {method: 'DELETE'});")
	want(t, got, "DELETE /api/after", "fetch")
	want(t, got, " /api/nested/EXPR/end", "stringLiteral")
}

func TestRoutesJoinConstantsAndFollowTheSentName(t *testing.T) {
	got := endpoints(t, `const og="identity/",ig="workshop/",sg={LOGIN:"api/auth/login",GET_VIDEO:"api/v2/user/videos/<videoId>",ORDERS:"api/shop/orders",POST:"/community/api/v2/community/posts/{postId}"};
	function* login(t,n){const e=og+sg.LOGIN;let i={"Content-Type":"application/json"};
	  const a=yield fetch(e,{headers:i,method:"POST",body:JSON.stringify({email:t,password:n})});}
	function* video(r){const e=og+sg.GET_VIDEO;const a=yield fetch(e.replace("<videoId>",r),{headers:{},method:"GET"});}
	function* orders(){const e=ig+sg.ORDERS;yield fetch(e,{method:"POST",body:JSON.stringify({quantity:1})});}
	function post(r){return axios.get(`+"`${sg.POST}`"+`.replace("{postId}",r))}
	function unsent(){return ig+sg.ORDERS+"/"+id}`)
	want(t, got, "POST identity/api/auth/login", "fetch", "email", "password")
	want(t, got, "GET identity/api/v2/user/videos/EXPR", "fetch")
	want(t, got, "POST workshop/api/shop/orders", "fetch", "quantity")
	want(t, got, "GET /community/api/v2/community/posts/EXPR", "axios.get")
	want(t, got, " workshop/api/shop/orders/EXPR", "stringLiteral")
	for _, k := range []string{" api/auth/login", " /community/api/v2/community/posts/EXPR", " identity/api/auth/login"} {
		if _, ok := got[k]; ok {
			t.Errorf("%q: a constant sent joined, or a join a call reported, is not reported bare; got %v", k, keys(got))
		}
	}
}

func TestRoutesSuppressAConstantOnlySentJoined(t *testing.T) {
	got := endpoints(t, `const p="/identity",r={LOGIN:"/api/auth/login"};
	function go(){return fetch(p+r.LOGIN,{method:"POST"})}`)
	want(t, got, "POST /identity/api/auth/login", "fetch")
	if _, ok := got[" /api/auth/login"]; ok {
		t.Errorf("a constant only sent joined is no route; got %v", keys(got))
	}
}

func TestRoutesDropNamesBoundTwice(t *testing.T) {
	got := endpoints(t, `var a="/one/",b={X:"api/x"};var a="/two/";
	function f(){const u=a+b.X;return fetch(u,{method:"PUT"})}`)
	for k := range got {
		if strings.HasPrefix(k, "PUT /one/") || strings.HasPrefix(k, "PUT /two/") {
			t.Errorf("a name bound to two values resolved: %s", k)
		}
	}
}

func TestRoutesFollowANameToJQueryAndXHR(t *testing.T) {
	got := endpoints(t, `function f(d){const u="/api/jq";$.ajax({url:u,type:"POST",data:{q:d}})}
	function g(){var x=new XMLHttpRequest(),v="/api/xhr/"+id;x.open("PUT",v)}
	function k(){const p="/api/plain";return fetch(p)}
	function h(){let w="/api/shadowed";w=other();fetch(w,{method:"POST"})}`)
	want(t, got, "POST /api/jq", "$.ajax", "q")
	want(t, got, "GET /api/plain", "fetch")
	want(t, got, "PUT /api/xhr/EXPR", "XMLHttpRequest.open")
	if _, ok := got["POST /api/shadowed"]; ok {
		t.Error("the last value given to a name wins")
	}
}

func TestRoutesTurnNamedParametersIntoPlaceholders(t *testing.T) {
	got := endpoints(t, `const a="/api/users/{userId}/posts", b="/api/videos/<videoId>", c="{not a route}";`)
	want(t, got, " /api/users/EXPR/posts", "stringLiteral")
	want(t, got, " /api/videos/EXPR", "stringLiteral")
	if len(got) != 2 {
		t.Errorf("got %v", keys(got))
	}
}

func TestRoutesStayFastOnLargeBundles(t *testing.T) {
	if testing.Short() {
		// Wall-clock bounds do not hold under emulated image builds.
		t.Skip("timing test")
	}
	var b strings.Builder
	b.WriteString(`var p="identity/",r={A:"api/a"};`)
	for i := 0; b.Len() < 2<<20; i++ {
		b.WriteString(`function f`)
		b.WriteString(strings.Repeat("x", i%7))
		b.WriteString(`(e,t){const n=p+r.A;var o=/["'\/]/g.test(e)?` + "`${e}/q`" + `:"/static/"+t;return fetch(n,{method:"POST",body:JSON.stringify({k:e})}).then(function(e){return e.json()})}`)
		b.WriteString("\n")
	}
	start := time.Now()
	got := endpoints(t, b.String())
	elapsed := time.Since(start)
	want(t, got, "POST identity/api/a", "fetch", "k")
	t.Logf("%d MiB in %s", b.Len()>>20, elapsed)
	if elapsed > 20*time.Second {
		t.Errorf("2 MiB took %s", elapsed)
	}
}

func TestRoutesKeepCallsFirstUnderTheFindingLimit(t *testing.T) {
	t.Setenv("JSMINER_MAX_FINDINGS", "2")
	var b strings.Builder
	for i := 0; i < 20; i++ {
		b.WriteString("const a" + strings.Repeat("x", i) + " = `/static/${v}/img" + strings.Repeat("y", i) + ".png`;\n")
	}
	b.WriteString(`$.ajax({url: "/api/late", type: "POST"}); window.open("/late/page.php?x=1");`)
	got := endpoints(t, b.String())
	want(t, got, "POST /api/late", "$.ajax")
	want(t, got, "GET /late/page.php?x=1", "window.open")
}

func TestRoutesKeepTheBareRouteBehindAnUnknownPrefix(t *testing.T) {
	got := endpoints(t, `const R={LOGIN:"/api/auth/login"};
	function go(){return fetch(cfg.base+R.LOGIN,{method:"POST"})}`)
	want(t, got, "POST EXPR/api/auth/login", "fetch")
	want(t, got, " /api/auth/login", "stringLiteral")
}

func TestRoutesLeaveParametersThatShadowAConstant(t *testing.T) {
	got := endpoints(t, `t="/api/a";
	function f(t){return t+"/details"}
	const g=({t})=>fetch(t+"/x");
	try{}catch(t){location.href=t+"/err"}`)
	for k := range got {
		if strings.Contains(k, "/api/a/") {
			t.Errorf("a parameter resolved to a constant of the same name: %s", k)
		}
	}
}

func TestRoutesStopCopyingLongChains(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test")
	}
	var b strings.Builder
	b.WriteString(`const p="/api/";var h=p`)
	for i := 0; i < 50000; i++ {
		b.WriteString(`+"<div class='row'>cell</div>"`)
	}
	b.WriteString(";")
	start := time.Now()
	got := endpoints(t, b.String())
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("a 50,000-part chain took %s", elapsed)
	}
	for k := range got {
		if len(k) > 64 {
			t.Errorf("a long chain is no route: %.80s", k)
		}
	}
}
