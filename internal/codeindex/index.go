// Package codeindex builds a lightweight, deterministic index of a
// codebase (Go routes/symbols, bundled admin frontend menus, Vue/TS/JS
// views and API calls, SQL migrations) and answers "where is X defined /
// managed" queries in milliseconds. The index is cached per
// (repo root, git HEAD) and rebuilt when HEAD changes.
package codeindex

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Kind groups entries for output.
type Kind string

const (
	KindRoute  Kind = "route"
	KindUI     Kind = "ui"
	KindTable  Kind = "table"
	KindSymbol Kind = "symbol"
)

// Entry is one indexed item.
type Entry struct {
	Kind Kind
	Name string // route pattern, label, table or symbol name
	File string // repo-relative path
	Line int
	Info string // extra detail (handler, permission, receiver...)
	text string // lowercase searchable text
}

// Index is an immutable snapshot of one repository state.
type Index struct {
	Root      string
	Head      string
	Entries   []Entry
	Files     int
	BuildTime time.Duration
	BuiltAt   time.Time
}

type cacheSlot struct {
	mu  sync.Mutex
	idx *Index
}

var (
	cacheMu sync.Mutex
	cache   = map[string]*cacheSlot{}
)

func gitHead(root string) string {
	out, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Get returns the cached index for root, rebuilding it when the git HEAD
// changed. The bool reports whether the cached copy was reused. For a
// non-git directory the index is cached for 2 minutes.
func Get(root string) (*Index, bool, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, false, err
	}
	cacheMu.Lock()
	slot := cache[abs]
	if slot == nil {
		slot = &cacheSlot{}
		cache[abs] = slot
	}
	cacheMu.Unlock()

	slot.mu.Lock()
	defer slot.mu.Unlock()
	head := gitHead(abs)
	if slot.idx != nil {
		if head != "" && slot.idx.Head == head {
			return slot.idx, true, nil
		}
		if head == "" && slot.idx.Head == "" && time.Since(slot.idx.BuiltAt) < 2*time.Minute {
			return slot.idx, true, nil
		}
	}
	idx, err := Build(abs)
	if err != nil {
		return nil, false, err
	}
	idx.Head = head
	slot.idx = idx
	return idx, false, nil
}

var skipDirs = map[string]bool{
	".git": true, "node_modules": true, "vendor": true, "bin": true,
	"artifacts": true, "logs": true, "worklog": true, ".cache": true,
}

// Build scans root and returns a fresh index.
func Build(root string) (*Index, error) {
	start := time.Now()
	st, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", root)
	}
	idx := &Index{Root: root, BuiltAt: time.Now()}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		name := d.Name()
		ext := strings.ToLower(filepath.Ext(name))
		inDist := strings.Contains(rel, "/dist/") || strings.HasPrefix(rel, "dist/")
		switch {
		case ext == ".go":
			if strings.HasSuffix(name, "_test.go") {
				return nil
			}
			idx.Files++
			idx.indexGo(p, rel)
		case ext == ".sql":
			idx.Files++
			idx.indexSQL(p, rel)
		case inDist && (ext == ".js" || ext == ".html"):
			if info, e := d.Info(); e == nil && info.Size() > 8<<20 {
				return nil
			}
			idx.Files++
			idx.indexAdminBundle(p, rel)
		case !inDist && (ext == ".vue" || ext == ".ts" || ext == ".js" || ext == ".tsx" || ext == ".jsx"):
			if strings.HasSuffix(name, ".min.js") || strings.HasSuffix(name, ".d.ts") {
				return nil
			}
			idx.Files++
			idx.indexFrontend(p, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	idx.BuildTime = time.Since(start)
	return idx, nil
}

func (idx *Index) add(e Entry) {
	e.text = strings.ToLower(e.Name + " " + e.File + " " + e.Info)
	idx.Entries = append(idx.Entries, e)
}

var routeMethods = map[string]bool{"HandleFunc": true, "Handle": true, "GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true, "OPTIONS": true, "Any": true}

func (idx *Index) indexGo(p, rel string) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
	if f == nil {
		_ = err
		return
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			recv := ""
			if d.Recv != nil && len(d.Recv.List) > 0 {
				recv = recvName(d.Recv.List[0].Type) + "."
			}
			if d.Name.IsExported() || strings.HasPrefix(d.Name.Name, "handle") {
				idx.add(Entry{Kind: KindSymbol, Name: recv + d.Name.Name, File: rel, Line: fset.Position(d.Pos()).Line})
			}
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, s := range d.Specs {
				if ts, ok := s.(*ast.TypeSpec); ok && ts.Name.IsExported() {
					idx.add(Entry{Kind: KindSymbol, Name: "type " + ts.Name.Name, File: rel, Line: fset.Position(ts.Pos()).Line})
				}
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !routeMethods[sel.Sel.Name] {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		pattern, uerr := strconv.Unquote(lit.Value)
		if uerr != nil {
			pattern = lit.Value[1 : len(lit.Value)-1]
		}
		if !strings.Contains(pattern, "/") {
			return true
		}
		handler := ""
		if len(call.Args) > 1 {
			handler = handlerName(call.Args[len(call.Args)-1])
		}
		idx.add(Entry{Kind: KindRoute, Name: pattern, File: rel, Line: fset.Position(call.Pos()).Line, Info: handler})
		return true
	})
}

func recvName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return recvName(t.X)
	}
	return ""
}

// handlerName digs through wrappers like a.require("x","write", platformRootOnly(a.handleX)).
func handlerName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.SelectorExpr:
		return t.Sel.Name
	case *ast.Ident:
		return t.Name
	case *ast.CallExpr:
		for i := len(t.Args) - 1; i >= 0; i-- {
			if n := handlerName(t.Args[i]); strings.Contains(strings.ToLower(n), "handle") {
				return n
			}
		}
		if len(t.Args) > 0 {
			return handlerName(t.Args[len(t.Args)-1])
		}
	case *ast.FuncLit:
		return "func"
	}
	return ""
}

var (
	menuRe = regexp.MustCompile("(?:id|page|key)\\s*:\\s*[\"'" + "\\x60" + "]([A-Za-z0-9_\\-]+)[\"'" + "\\x60" + "]\\s*,\\s*(?:label|title|name|text)\\s*:\\s*[\"'" + "\\x60" + "]([^\"'" + "\\x60" + "\n]{1,40})[\"'" + "\\x60" + "](?:\\s*,\\s*perm\\s*:\\s*[\"'" + "\\x60" + "]([^\"'" + "\\x60" + "]+)[\"'" + "\\x60" + "])?")
	apiRe  = regexp.MustCompile("[\"'" + "\\x60" + "\\s(](/(?:api|admin|ops|play)/[A-Za-z0-9_\\-/{}$.:]*)")
	permRe = regexp.MustCompile("[\"'" + "\\x60" + "]([a-z][a-z0-9_]*:[a-z_]+)[\"'" + "\\x60" + "]")
	dataPg = regexp.MustCompile("data-page=[\"']([A-Za-z0-9_\\-]+)[\"']")
)

func lineOf(src string, off int) int {
	return 1 + strings.Count(src[:off], "\n")
}

func (idx *Index) indexAdminBundle(p, rel string) {
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	src := string(b)
	seen := map[string]bool{}
	for _, m := range menuRe.FindAllStringSubmatchIndex(src, -1) {
		id := src[m[2]:m[3]]
		label := src[m[4]:m[5]]
		perm := ""
		if m[6] >= 0 {
			perm = src[m[6]:m[7]]
		}
		key := "menu:" + id + ":" + label
		if seen[key] {
			continue
		}
		seen[key] = true
		info := "page id=" + id
		if perm != "" {
			info += " perm=" + perm
		}
		idx.add(Entry{Kind: KindUI, Name: label, File: rel, Line: lineOf(src, m[0]), Info: info + " menu"})
	}
	for _, m := range dataPg.FindAllStringSubmatchIndex(src, -1) {
		id := src[m[2]:m[3]]
		key := "datapage:" + id
		if seen[key] {
			continue
		}
		seen[key] = true
		idx.add(Entry{Kind: KindUI, Name: id, File: rel, Line: lineOf(src, m[0]), Info: "data-page=" + id})
	}
	for _, m := range apiRe.FindAllStringSubmatchIndex(src, -1) {
		path := src[m[2]:m[3]]
		key := "api:" + path
		if seen[key] {
			continue
		}
		seen[key] = true
		idx.add(Entry{Kind: KindUI, Name: path, File: rel, Line: lineOf(src, m[0]), Info: "admin frontend API call"})
	}
	for _, m := range permRe.FindAllStringSubmatchIndex(src, -1) {
		perm := src[m[2]:m[3]]
		key := "perm:" + perm
		if seen[key] {
			continue
		}
		seen[key] = true
		idx.add(Entry{Kind: KindUI, Name: perm, File: rel, Line: lineOf(src, m[0]), Info: "permission key"})
	}
}

var feRouteRe = regexp.MustCompile("path\\s*:\\s*[\"'" + "\\x60" + "]([^\"'" + "\\x60" + "\n]+)[\"'" + "\\x60" + "]")

func (idx *Index) indexFrontend(p, rel string) {
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	if len(b) > 2<<20 {
		return
	}
	src := string(b)
	base := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
	idx.add(Entry{Kind: KindUI, Name: base, File: rel, Line: 1, Info: "frontend file"})
	seen := map[string]bool{}
	for _, m := range feRouteRe.FindAllStringSubmatchIndex(src, -1) {
		r := src[m[2]:m[3]]
		if seen["r:"+r] || len(r) > 80 {
			continue
		}
		seen["r:"+r] = true
		idx.add(Entry{Kind: KindUI, Name: r, File: rel, Line: lineOf(src, m[0]), Info: "frontend route"})
	}
	for _, m := range apiRe.FindAllStringSubmatchIndex(src, -1) {
		path := src[m[2]:m[3]]
		if seen["a:"+path] {
			continue
		}
		seen["a:"+path] = true
		idx.add(Entry{Kind: KindUI, Name: path, File: rel, Line: lineOf(src, m[0]), Info: "frontend API call"})
	}
}

var sqlTableRe = regexp.MustCompile("(?i)\\b(CREATE|ALTER)\\s+TABLE\\s+(?:IF\\s+(?:NOT\\s+)?EXISTS\\s+)?[\"'" + "\\x60" + "]?([A-Za-z_][A-Za-z0-9_.]*)")

func (idx *Index) indexSQL(p, rel string) {
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	src := string(b)
	for _, m := range sqlTableRe.FindAllStringSubmatchIndex(src, -1) {
		verb := strings.ToUpper(src[m[2]:m[3]])
		tbl := src[m[4]:m[5]]
		if i := strings.LastIndex(tbl, "."); i >= 0 {
			tbl = tbl[i+1:]
		}
		idx.add(Entry{Kind: KindTable, Name: tbl, File: rel, Line: lineOf(src, m[0]), Info: verb + " TABLE"})
	}
}
