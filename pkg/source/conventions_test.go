package source

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const httpClientImport = "github.com/bruin-data/ingestr/pkg/http"

// Sources that call an HTTP API without a client-side limiter. Do not add to
// this list: set httpclient.WithRateLimiter at ~80% of the vendor's documented
// limit instead.
var sourcesWithoutRateLimiter = []string{
	"anthropic", "atlassian", "couchdb", "fluxx", "granola", "personio",
	"phantombuster", "polymarket", "posthog", "primer", "ripestat",
	"sharepoint", "smartsheet", "socrata", "solidgate", "tiktok_ads",
}

type sourcePackage struct {
	name  string
	files map[string]*ast.File
	fset  *token.FileSet
}

func loadSourcePackages(t *testing.T) []sourcePackage {
	t.Helper()
	dirs, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var pkgs []sourcePackage
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		fset := token.NewFileSet()
		matches, err := filepath.Glob(filepath.Join(dir.Name(), "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]*ast.File{}
		for _, path := range matches {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			files[path] = file
		}
		if len(files) > 0 {
			pkgs = append(pkgs, sourcePackage{name: dir.Name(), files: files, fset: fset})
		}
	}
	return pkgs
}

func isSelector(expr ast.Expr, pkg, name string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == pkg
}

// Arrow timestamps leave every source in microseconds; destinations rely on it.
func TestSourcesEmitMicrosecondTimestamps(t *testing.T) {
	nonMicro := map[string]bool{"Second": true, "Millisecond": true, "Nanosecond": true}
	for _, pkg := range loadSourcePackages(t) {
		for _, file := range pkg.files {
			ast.Inspect(file, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CompositeLit:
					if !isSelector(node.Type, "arrow", "TimestampType") {
						return true
					}
					for _, elt := range node.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						if key, ok := kv.Key.(*ast.Ident); !ok || key.Name != "Unit" {
							continue
						}
						if sel, ok := kv.Value.(*ast.SelectorExpr); ok && nonMicro[sel.Sel.Name] {
							t.Errorf("%s: arrow.TimestampType with Unit arrow.%s; sources must emit arrow.Microsecond timestamps",
								pkg.fset.Position(node.Pos()), sel.Sel.Name)
						}
					}
				case *ast.SelectorExpr:
					if strings.HasPrefix(node.Sel.Name, "Timestamp_") && node.Sel.Name != "Timestamp_us" && isSelector(node.X, "arrow", "FixedWidthTypes") {
						t.Errorf("%s: arrow.FixedWidthTypes.%s; sources must emit arrow.FixedWidthTypes.Timestamp_us",
							pkg.fset.Position(node.Pos()), node.Sel.Name)
					}
				}
				return true
			})
		}
	}
}

func TestSourcesRegisterTheirSchemes(t *testing.T) {
	for _, pkg := range loadSourcePackages(t) {
		if pkg.name == "adbc" {
			continue
		}
		_, registered := pkg.files[filepath.Join(pkg.name, "register.go")]
		for _, file := range pkg.files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "New") && strings.HasSuffix(fn.Name.Name, "Source") && !registered {
					t.Errorf("pkg/source/%s defines %s but has no register.go; call registry.RegisterSource in its init() and run make generate", pkg.name, fn.Name.Name)
				}
			}
		}
	}
}

func TestHTTPSourcesUseRateLimiter(t *testing.T) {
	for _, pkg := range loadSourcePackages(t) {
		importsHTTPClient, limited := false, false
		for _, file := range pkg.files {
			for _, imp := range file.Imports {
				if p, _ := strconv.Unquote(imp.Path.Value); p == httpClientImport {
					importsHTTPClient = true
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && (strings.HasPrefix(sel.Sel.Name, "WithRateLimiter") || sel.Sel.Name == "NewRateLimiter" || isSelector(sel, "rate", "NewLimiter")) {
					limited = true
				}
				return !limited
			})
		}
		allowed := slices.Contains(sourcesWithoutRateLimiter, pkg.name)
		switch {
		case importsHTTPClient && !limited && !allowed:
			t.Errorf("pkg/source/%s calls an HTTP API without a rate limiter; set httpclient.WithRateLimiter(rateLimit, rateLimitBurst) in Connect at ~80%% of the vendor's documented limit", pkg.name)
		case allowed && (limited || !importsHTTPClient):
			t.Errorf("pkg/source/%s no longer needs an exemption; remove it from sourcesWithoutRateLimiter", pkg.name)
		}
	}
}
