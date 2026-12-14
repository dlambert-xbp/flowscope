package main

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"github.com/dlambert-xbp/flowscope/internal/authz"
)

// openAPISpecPath is api/openapi.yaml, relative to this package: go test
// runs with the package directory as the working directory.
const openAPISpecPath = "../../api/openapi.yaml"

// notInContract lists the route patterns the api serves that are not
// part of the REST contract, with the reason. Everything else newRouter
// registers must be in api/openapi.yaml.
//
// An entry is a chi pattern as chi.Walk reports it. An entry that does
// not end in a slash or a wildcard also covers the same pattern followed
// by "/" and by "/*": mounting a plain http.Handler at /debug registers
// /debug, /debug/ and /debug/*, and the one entry "/debug" excludes all
// three.
var notInContract = map[string]string{
	"/*": "the embedded static dashboard mounted at /",
}

// excludedFromContract reports whether a chi pattern is covered by
// notInContract.
func excludedFromContract(pattern string) bool {
	if _, ok := notInContract[pattern]; ok {
		return true
	}
	for _, suffix := range []string{"/*", "/"} {
		if base := strings.TrimSuffix(pattern, suffix); base != pattern && base != "" {
			_, ok := notInContract[base]
			return ok
		}
	}
	return false
}

// openAPIMethods are the keys of a path item that are operations. A
// path item may also hold summary, description, servers and parameters.
var openAPIMethods = map[string]bool{
	"get": true, "put": true, "post": true, "delete": true,
	"options": true, "head": true, "patch": true, "trace": true,
}

// openAPIScopes are the values x-flowscope-scope may take.
var openAPIScopes = map[string]bool{"public": true, "read": true, "write": true, "admin": true}

var pathParam = regexp.MustCompile(`\{([^}]+)\}`)

// normaliseChiPattern turns a chi route pattern into the form an
// OpenAPI path takes: {id:[0-9]+} becomes {id}, the doubled slash chi
// leaves where a subrouter is mounted is collapsed, and a trailing slash
// is dropped (a subrouter's own "/" route is walked as "/prefix/" and
// serves "/prefix"). A wildcard is kept: OpenAPI has no path for a
// subtree, so registeredRoutes reports such a route instead.
func normaliseChiPattern(p string) string {
	p = stripChiRegexes(p)
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	if len(p) > 1 {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}

// stripChiRegexes rewrites each {name:regex} in a chi pattern as {name}.
// The regex may itself hold braces ({id:[0-9]{4}}), so the parameter's
// end is found by counting them.
func stripChiRegexes(p string) string {
	var b strings.Builder
	depth, inRegex := 0, false
	for _, c := range p {
		switch c {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				inRegex = false
			}
		case ':':
			if depth == 1 && !inRegex {
				inRegex = true
				continue
			}
		}
		if !inRegex {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func TestNormaliseChiPattern(t *testing.T) {
	for in, want := range map[string]string{
		"/api/alerts/{id}":          "/api/alerts/{id}",
		"/api/alerts/{id:[0-9]+}":   "/api/alerts/{id}",
		"/api/x/{a:[a-z]{2}}/{b}":   "/api/x/{a}/{b}",
		"/files/*":                  "/files/*",
		"/api//devices/":            "/api/devices",
		"/":                         "/",
		"/api/flows/export.csv":     "/api/flows/export.csv",
		"/api/x/{id:[0-9]+}/sub/*":  "/api/x/{id}/sub/*",
		"/api/y/{name:[^/]+}/thing": "/api/y/{name}/thing",
	} {
		if got := normaliseChiPattern(in); got != want {
			t.Errorf("normaliseChiPattern(%q) = %q, want %q", in, got, want)
		}
	}
}

// registeredRoutes walks the router the api serves and returns its
// routes as "METHOD /path" keys, less those in notInContract, with the
// routes the spec cannot describe as problems.
func registeredRoutes(t *testing.T) (map[string]bool, []string) {
	t.Helper()
	// The handlers are never called, so they need no collaborators.
	return walkRoutes(t, newRouter(authz.Config{}, &handlers{}))
}

// walkRoutes is registeredRoutes for any router. Two kinds of route are
// problems rather than keys: a wildcard route, which no OpenAPI path can
// stand for, and a route whose key another pattern already has ("/x"
// and "/x/"), since one operation in the spec would then pass for both.
func walkRoutes(t *testing.T, router chi.Routes) (map[string]bool, []string) {
	t.Helper()
	routes := map[string]bool{}
	from := map[string]string{} // key → the chi pattern it came from
	var problems []string
	err := chi.Walk(router, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if excludedFromContract(pattern) {
			return nil
		}
		method = strings.ToUpper(method)
		norm := normaliseChiPattern(pattern)
		if strings.Contains(norm, "*") {
			problems = append(problems, fmt.Sprintf(
				"route %s %s is a wildcard, which the spec cannot describe: list the pattern in notInContract with the reason", method, pattern))
			return nil
		}
		key := method + " " + norm
		if prev, ok := from[key]; ok && prev != pattern {
			problems = append(problems, fmt.Sprintf(
				"routes %s and %s are both %s in the spec: list one in notInContract with the reason", prev, pattern, key))
		}
		from[key] = pattern
		routes[key] = true
		return nil
	})
	if err != nil {
		t.Fatalf("walk router: %v", err)
	}
	return routes, problems
}

// TestWalkRoutes covers the routes the current router has none of: a
// wildcard, a trailing-slash twin, a subrouter and a mounted handler.
func TestWalkRoutes(t *testing.T) {
	nop := func(http.ResponseWriter, *http.Request) {}
	r := chi.NewRouter()
	r.Get("/api/a", nop)
	r.Get("/api/a/", nop) // same key as /api/a
	r.Get("/api/b", nop)
	r.Get("/api/b/*", nop) // a subtree beside the exact path
	r.Route("/api/c", func(r chi.Router) {
		r.Get("/", nop) // walked as /api/c/, serves /api/c
		r.Get("/{id:[0-9]+}", nop)
	})
	r.Mount("/debug", http.HandlerFunc(nop)) // /debug, /debug/, /debug/* for every method

	notInContract["/debug"] = "test"
	defer delete(notInContract, "/debug")

	routes, problems := walkRoutes(t, r)
	var got []string
	for k := range routes {
		got = append(got, k)
	}
	sort.Strings(got)
	want := []string{"GET /api/a", "GET /api/b", "GET /api/c", "GET /api/c/{id}"}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Errorf("routes = %v, want %v", got, want)
	}
	sort.Strings(problems)
	if len(problems) != 2 ||
		!strings.Contains(problems[0], "GET /api/b/* is a wildcard") ||
		!strings.Contains(problems[1], "/api/a and /api/a/ are both GET /api/a") {
		t.Errorf("problems = %q, want the /api/b/* wildcard and the /api/a twin", problems)
	}
}

// loadOpenAPISpec parses api/openapi.yaml into generic maps.
func loadOpenAPISpec(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(openAPISpecPath)
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s is not valid YAML: %v", openAPISpecPath, err)
	}
	return doc
}

// resolveRef follows a local "#/a/b/c" reference from the document root.
func resolveRef(doc map[string]any, ref string) (any, bool) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, false
	}
	var cur any = doc
	for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// collectRefs appends every $ref value found under v.
func collectRefs(v any, at string, out map[string]string) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if s, ok := child.(string); ok && k == "$ref" {
				out[at] = s
				continue
			}
			collectRefs(child, at+"/"+k, out)
		}
	case []any:
		for i, child := range x {
			collectRefs(child, fmt.Sprintf("%s/%d", at, i), out)
		}
	}
}

// pathParamNames returns the names of an operation's path parameters,
// following parameter references. The path item's own parameters apply
// to each of its operations, so they count too.
func pathParamNames(doc map[string]any, item, op map[string]any) map[string]bool {
	names := map[string]bool{}
	params, _ := item["parameters"].([]any)
	opParams, _ := op["parameters"].([]any)
	for _, p := range append(append([]any{}, params...), opParams...) {
		pm, _ := p.(map[string]any)
		if ref, ok := pm["$ref"].(string); ok {
			target, _ := resolveRef(doc, ref)
			pm, _ = target.(map[string]any)
		}
		if pm["in"] == "path" {
			if name, ok := pm["name"].(string); ok {
				names[name] = true
			}
		}
	}
	return names
}

// TestOpenAPIContract fails when api/openapi.yaml and the routes the
// api registers disagree: a route with no operation in the spec, or an
// operation no route serves. It also checks what a client generator
// needs of every operation: a unique operationId, at least one
// response, an auth scope, path parameters that match the path, and
// references that resolve.
//
// It compares methods and path templates only. Whether a handler's
// parameters and response body match the schemas is not checked here.
func TestOpenAPIContract(t *testing.T) {
	doc := loadOpenAPISpec(t)
	if v, _ := doc["openapi"].(string); !strings.HasPrefix(v, "3.0.") {
		t.Errorf("openapi version = %q, want 3.0.x", v)
	}
	paths, ok := doc["paths"].(map[string]any)
	if !ok || len(paths) == 0 {
		t.Fatalf("%s has no paths", openAPISpecPath)
	}

	var problems []string
	specOps := map[string]bool{}
	opIDs := map[string]string{}
	for path, item := range paths {
		itemMap, ok := item.(map[string]any)
		if !ok {
			problems = append(problems, fmt.Sprintf("spec path %s is not a mapping", path))
			continue
		}
		for method, rawOp := range itemMap {
			if !openAPIMethods[method] {
				continue
			}
			key := strings.ToUpper(method) + " " + path
			specOps[key] = true
			op, ok := rawOp.(map[string]any)
			if !ok {
				problems = append(problems, key+": operation is not a mapping")
				continue
			}
			id, _ := op["operationId"].(string)
			switch {
			case id == "":
				problems = append(problems, key+": no operationId")
			case opIDs[id] != "":
				problems = append(problems, fmt.Sprintf("%s: operationId %q is already used by %s", key, id, opIDs[id]))
			default:
				opIDs[id] = key
			}
			if responses, _ := op["responses"].(map[string]any); len(responses) == 0 {
				problems = append(problems, key+": no responses")
			}
			if scope, _ := op["x-flowscope-scope"].(string); !openAPIScopes[scope] {
				problems = append(problems, fmt.Sprintf("%s: x-flowscope-scope is %q, want public, read, write or admin", key, scope))
			}
			declared := pathParamNames(doc, itemMap, op)
			inPath := map[string]bool{}
			for _, m := range pathParam.FindAllStringSubmatch(path, -1) {
				inPath[m[1]] = true
				if !declared[m[1]] {
					problems = append(problems, fmt.Sprintf("%s: path parameter {%s} is not declared", key, m[1]))
				}
			}
			for name := range declared {
				if !inPath[name] {
					problems = append(problems, fmt.Sprintf("%s: declares path parameter %q that is not in the path", key, name))
				}
			}
		}
	}

	refs := map[string]string{}
	collectRefs(doc, "#", refs)
	for at, ref := range refs {
		if _, ok := resolveRef(doc, ref); !ok {
			problems = append(problems, fmt.Sprintf("%s: $ref %q does not resolve", at, ref))
		}
	}

	routes, routeProblems := registeredRoutes(t)
	problems = append(problems, routeProblems...)
	for key := range routes {
		if !specOps[key] {
			problems = append(problems, "route not in the spec: "+key)
		}
	}
	for key := range specOps {
		if !routes[key] {
			problems = append(problems, "spec operation no route serves: "+key)
		}
	}

	t.Logf("%d routes registered, %d operations in the spec", len(routes), len(specOps))
	if len(problems) > 0 {
		sort.Strings(problems)
		t.Fatalf("%s and the routes in cmd/api (newRouter) disagree, %d problem(s):\n  %s\n"+
			"Change the spec and the router in the same commit. A route that is not part of the REST contract goes in notInContract.",
			openAPISpecPath, len(problems), strings.Join(problems, "\n  "))
	}
}
