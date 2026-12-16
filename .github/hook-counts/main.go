// Command hookcounts builds a CLI with an overlay for the current target.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/format"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const module = "github.com/angelnicolasc/graymatter"

type unit struct {
	ImportPath, Dir, Export string
	GoFiles, CgoFiles       []string
	Module                  *struct{ Path string }
}
type site struct{ Package, Function, API, Operation, File string }
type edit struct {
	start, end int
	text       string
}

var (
	files        = token.NewFileSet()
	overlay      = map[string]string{}
	sources      = map[string][2]string{}
	sites        = map[string]site{}
	frequencies  = map[string]int{}
	kinds        = map[string]int{}
	declarations = map[string]bool{}
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func goCommand(args ...string) []byte {
	cmd := exec.Command("go", args...)
	cmd.Stderr = os.Stderr
	b, err := cmd.Output()
	check(err)
	return b
}

func write(path string, v any) {
	b, err := json.MarshalIndent(v, "", "  ")
	check(err)
	check(os.WriteFile(path, append(b, '\n'), 0600))
}

// Keys describe APIs, never product files or baseline call sites.
func rules() map[string]string {
	m := map[string]string{}
	add := func(pkg, kind, names string) {
		for _, n := range strings.Fields(names) {
			key := pkg + "." + n
			if m[key] != "" {
				panic("ambiguous API: " + key)
			}
			m[key] = kind
		}
	}
	for _, p := range []string{"os", "os.Root"} {
		add(p, "open", "Open OpenFile OpenRoot Create WriteFile")
		add(p, "whole", "ReadFile ReadDir")
		add(p, "stat", "Stat")
		add(p, "lstat", "Lstat")
		add(p, "read", "Readlink")
	}
	add("os", "open", "CreateTemp")
	add("os", "inRoot", "OpenInRoot")
	add("os.File", "read", "Read ReadAt ReadDir Readdir Readdirnames WriteTo")
	add("os.File", "stat", "Stat")
	add("io", "reader", "ReadAll ReadFull ReadAtLeast")
	add("io", "copy", "Copy CopyN CopyBuffer")
	add("bufio", "adapter", "NewReader NewReaderSize NewScanner")
	add("io", "adapter", "NewSectionReader")
	add("io/ioutil", "reader", "ReadAll")
	add("io/ioutil", "whole", "ReadFile ReadDir")
	add("io/ioutil", "open", "TempFile WriteFile")
	add("go.etcd.io/bbolt", "open", "Open")
	add("crypto/hmac", "hmac", "New")
	add("os/exec.Cmd", "launch", "Start")
	add("os/exec.Cmd", "process", "Run Output CombinedOutput")
	add("os", "process", "StartProcess")
	add("net/rpc.Client", "rpc", "Call Go")
	add("net/rpc", "connect", "NewClient NewClientWithCodec Dial DialHTTP DialHTTPPath")
	add("net/rpc/jsonrpc", "connect", "Dial NewClient")
	add("net/rpc.Server", "serve", "ServeCodec ServeConn")
	add("net/rpc", "serve", "ServeCodec ServeConn")
	for _, p := range []string{"syscall", "golang.org/x/sys/unix", "golang.org/x/sys/windows"} {
		add(p, "process", "Exec ForkExec StartProcess CreateProcess CreateProcessAsUser")
		add(p, "open", "Open Creat")
		add(p, "stat", "Stat")
		add(p, "lstat", "Lstat")
		// Opaque descriptors require a verified file identity before use.
		add(p, "opaque", "Openat Openat2 Fstat Fstatat Statfs Read ReadFile Pread Readlink CreateFile NtCreateFile GetFileInformationByHandle GetFileInformationByHandleEx")
	}
	return m
}

var api = rules()
var boundary = regexp.MustCompile("^(Open|OpenFile|OpenRoot|Read|ReadAt|ReadDir|ReadFile|Stat|Lstat|Call|Go|Start|CombinedOutput|Output)$")

func classify(fn *types.Func) (string, string) {
	if fn == nil || fn.Pkg() == nil {
		return "", ""
	}
	pkg := fn.Pkg().Path()
	key := pkg
	recv := fn.Type().(*types.Signature).Recv()
	if recv != nil {
		t := types.Unalias(recv.Type())
		if ptr, ok := t.(*types.Pointer); ok {
			t = types.Unalias(ptr.Elem())
		}
		if named, ok := t.(*types.Named); ok {
			key += "." + named.Obj().Name()
		}
		if _, ok := t.Underlying().(*types.Interface); ok {
			switch fn.Name() {
			case "Read", "ReadAt", "ReadDir", "Stat":
				return key + "." + fn.Name(), "stream"
			case "Open", "OpenFile", "OpenRoot", "ReadFile", "Lstat", "Call", "Go", "Start", "Run", "Output", "CombinedOutput":
				return key + "." + fn.Name(), "opaque"
			}
		}
	}
	key += "." + fn.Name()
	if kind := api[key]; kind != "" {
		return key, kind
	}
	switch pkg {
	case "io/fs":
		if boundary.MatchString(fn.Name()) {
			return key, "opaque"
		}
	case "os", "os/exec", "net/rpc", "crypto/hmac", "io/ioutil":
		if boundary.MatchString(fn.Name()) {
			panic("unclassified operation: " + key)
		}
	}
	return "", ""
}

func instrument(pkg unit, file *ast.File, info *types.Info, out string) {
	path := files.PositionFor(file.Pos(), false).Filename
	cwd, err := os.Getwd()
	check(err)
	rel, err := filepath.Rel(cwd, path)
	check(err)
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		panic("source outside checkout")
	}
	rel = filepath.ToSlash(rel)
	src, err := os.ReadFile(path)
	check(err)
	offset := func(p token.Pos) int { return files.PositionFor(p, false).Offset }
	var edits []edit
	selectors := map[*ast.Ident]*ast.SelectorExpr{}
	top := map[ast.Node]bool{}
	for _, decl := range file.Decls {
		top[decl] = true
	}
	function := "init"
	ast.Inspect(file, func(node ast.Node) bool {
		if top[node] {
			function = "init"
		}
		var id *ast.Ident
		var sel *types.Selection
		owner := "nil"
		switch n := node.(type) {
		case *ast.FuncDecl:
			fn, ok := info.Defs[n.Name].(*types.Func)
			if !ok {
				panic("ambiguous function declaration in " + rel)
			}
			function = fn.FullName()
			declarations[pkg.ImportPath+"."+n.Name.Name] = true
			if n.Name.Name == "main" && pkg.ImportPath == module+"/cmd/graymatter" {
				at := offset(n.Body.Lbrace) + 1
				edits = append(edits, edit{at, at, "\ndefer hooktrace.Finish()\n"})
				kinds["main"]++
			}
		case *ast.GenDecl:
			if n.Tok == token.IMPORT {
				return false
			}
		case *ast.SelectorExpr:
			selectors[n.Sel] = n
			return true
		case *ast.Ident:
			id = n
			if parent := selectors[n]; parent != nil {
				node = parent
				sel = info.Selections[parent]
			}
			obj := info.Uses[id]
			if obj == nil || obj.Pkg() == nil {
				return true
			}
		default:
			return true
		}
		if id == nil {
			return true
		}
		fn, _ := info.Uses[id].(*types.Func)
		name, kind := classify(fn)
		if kind == "" {
			return true
		}
		expr := sel != nil && sel.Kind() == types.MethodExpr
		if sel != nil && !expr && (strings.HasPrefix(name, "os.Root.") || strings.HasPrefix(name, "os.File.") || kind == "launch" || kind == "stream") {
			x := node.(*ast.SelectorExpr).X
			root := x
			for {
				field, ok := root.(*ast.SelectorExpr)
				if !ok {
					break
				}
				root = field.X
			}
			if _, ok := root.(*ast.Ident); !ok {
				panic("ambiguous receiver in " + function + ": " + name)
			}
			owner = string(src[offset(x.Pos()):offset(x.End())])
			if _, ok := types.Unalias(info.TypeOf(x)).(*types.Named); ok && kind != "stream" {
				owner = "&" + owner
			}
		}
		start, end := offset(node.Pos()), offset(node.End())
		key := function + "|" + name
		if function == "init" {
			key = pkg.ImportPath + "." + key
		}
		frequencies[key]++
		code := fmt.Sprintf("%s#%d", key, frequencies[key])
		sites[code] = site{pkg.ImportPath, function, name, kind, rel}
		kinds[kind]++
		text := fmt.Sprintf("hooktrace.Wrap(%q, %q, %t, %s, %s)", code, kind, expr, src[start:end], owner)
		edits = append(edits, edit{start, end, text})
		return false
	})
	patched := src
	if len(edits) > 0 {
		at := offset(file.Name.End())
		edits = append(edits, edit{at, at, "\nimport hooktrace \"" + module + "/tools/hookcounts/observer\"\n"})
		sort.Slice(edits, func(i, j int) bool { return edits[i].start > edits[j].start })
		limit := len(src)
		for _, e := range edits {
			if e.end > limit {
				panic("overlapping operations in " + rel)
			}
			patched = append(append(append([]byte(nil), patched[:e.start]...), e.text...), patched[e.end:]...)
			limit = e.start
		}
		patched, err = format.Source(patched)
		check(err)
		dest := filepath.Join(out, "copies", rel)
		check(os.MkdirAll(filepath.Dir(dest), 0700))
		check(os.WriteFile(dest, patched, 0600))
		overlay[path] = dest
	}
	sources[rel] = [2]string{fmt.Sprintf("%x", sha256.Sum256(src)), fmt.Sprintf("%x", sha256.Sum256(patched))}
}

func main() {
	out := os.Args[1]
	dec := json.NewDecoder(strings.NewReader(string(goCommand("list", "-deps", "-export", "-json=ImportPath,Dir,Export,Module,GoFiles,CgoFiles", "./cmd/graymatter"))))
	exports := map[string]string{}
	var packages []unit
	for dec.More() {
		var p unit
		check(dec.Decode(&p))
		exports[p.ImportPath] = p.Export
		if p.Module != nil && (p.Module.Path == module || p.Module.Path == module+"/cmd/graymatter") {
			packages = append(packages, p)
		}
	}
	imp := importer.ForCompiler(files, "gc", func(path string) (io.ReadCloser, error) { return os.Open(exports[path]) })
	for _, p := range packages {
		if len(p.CgoFiles) > 0 {
			panic("unclassified cgo package: " + p.ImportPath)
		}
		var parsed []*ast.File
		for _, name := range p.GoFiles {
			f, err := parser.ParseFile(files, filepath.Join(p.Dir, name), nil, parser.ParseComments|parser.SkipObjectResolution)
			check(err)
			parsed = append(parsed, f)
		}
		info := types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
		cfg := types.Config{Importer: imp}
		_, err := cfg.Check(p.ImportPath, files, parsed, &info)
		check(err)
		for _, file := range parsed {
			instrument(p, file, &info, out)
		}
	}
	if kinds["main"] != 1 {
		panic("expected one CLI entry point")
	}
	for _, kind := range []string{"open", "whole", "reader", "stat", "lstat", "launch", "rpc", "connect", "serve"} {
		if kinds[kind] == 0 {
			panic("missing operation family: " + kind)
		}
	}
	write(filepath.Join(out, "declarations.json"), declarations)
	write(filepath.Join(out, "sites.json"), sites)
	write(filepath.Join(out, "sources.json"), sources)
	overlayFile := filepath.Join(out, "overlay.json")
	write(overlayFile, map[string]any{"Replace": overlay})
	goCommand("build", "-overlay="+overlayFile, "-o", os.Args[2], "./cmd/graymatter")
}
