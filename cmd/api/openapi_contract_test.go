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
var notInContract = map[string]string{
	"/*": "the embedded static dashboard mounted at /",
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
// OpenAPI path takes: {id:[0-9]+} becomes {id}, a trailing wildcard and
// a trailing slash are dropped, and the doubled slash chi leaves where a
// subrouter is mounted is collapsed.
func normaliseChiPattern(p string) string {
	p = stripChiRegexes(p)
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	p = strings.TrimSuffix(p, "*")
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
		"/files/*":                  "/files",
		"/api//devices/":            "/api/devices",
		"/":                         "/",
		"/api/flows/export.csv":     "/api/flows/export.csv",
		"/api/x/{id:[0-9]+}/sub/*":  "/api/x/{id}/sub",
		"/api/y/{name:[^/]+}/thing": "/api/y/{name}/thing",
	} {
		if got := normaliseChiPattern(in); got != want {
			t.Errorf("normaliseChiPattern(%q) = %q, want %q", in, got, want)
		}
	}
}

// registeredRoutes walks the router the api serves and returns its
// routes as "METHOD /path" keys, less those in notInContract.
func registeredRoutes(t *testing.T) map[string]bool {
	t.Helper()
	// The handlers are never called, so they need no collaborators.
	router := newRouter(authz.Config{}, &handlers{})
	routes := map[string]bool{}
	err := chi.Walk(router, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if _, skip := notInContract[pattern]; skip {
			return nil
		}
		routes[strings.ToUpper(method)+" "+normaliseChiPattern(pattern)] = true
		return nil
	})
	if err != nil {
		t.Fatalf("walk router: %v", err)
	}
	return routes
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
// following parameter references.
func pathParamNames(doc map[string]any, op map[string]any) map[string]bool {
	names := map[string]bool{}
	params, _ := op["parameters"].([]any)
	for _, p := range params {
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
			declared := pathParamNames(doc, op)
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

	routes := registeredRoutes(t)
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
			"Change the spec and the router in the same commit.",
			openAPISpecPath, len(problems), strings.Join(problems, "\n  "))
	}
}
