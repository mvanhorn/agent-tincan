// Package contract holds what two tincan programs must agree on: the
// comparison suites in Python, and the inventory of everything the Go
// program does, so no part is missed when it moves to another program.
package contract

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/mvanhorn/agent-tincan/internal/cli"
	"github.com/mvanhorn/agent-tincan/internal/mcpserver"
)

const inventoryFile = "inventory.json"

// areas are the parts of the program an entry can belong to.
var areas = []string{"client", "claude", "team", "relay", "gateway", "local-agents", "t3", "setup"}

// inventory maps each entry to the area that owns it. A command's entry
// lists its flags too, so a new flag needs a decision like a new command.
type inventory struct {
	Commands   map[string]command `json:"commands"` // "tincan" lists the global flags
	Tools      map[string]string  `json:"tools"`
	Routes     map[string]string  `json:"routes"`
	Sweep      map[string]string  `json:"sweep"`
	Background map[string]tasks   `json:"background"`
}

// tasks are the goroutines one function starts.
type tasks struct {
	Owner string `json:"owner"`
	Count int    `json:"count"`
}

type command struct {
	Owner string   `json:"owner"`
	Flags []string `json:"flags,omitempty"`
}

// TestInventory fails when the program gains or loses a command, flag, MCP
// tool, HTTP route, relay sweep step or background task that inventory.json
// does not list with an owner. Run it with UPDATE_INVENTORY=1 to add what is
// new, then fill in each empty owner.
func TestInventory(t *testing.T) {
	have := read(t)
	want := inventory{
		Commands:   map[string]command{},
		Tools:      map[string]string{},
		Routes:     map[string]string{},
		Sweep:      map[string]string{},
		Background: map[string]tasks{},
	}
	var walk func(c *cobra.Command, prefix string)
	walk = func(c *cobra.Command, prefix string) {
		for _, sub := range c.Commands() {
			name := prefix + sub.Name()
			var flags []string
			sub.LocalFlags().VisitAll(func(f *pflag.Flag) { flags = append(flags, f.Name) })
			slices.Sort(flags)
			want.Commands[name] = command{Owner: have.Commands[name].Owner, Flags: flags}
			walk(sub, name+" ")
		}
	}
	root := cli.Root()
	var global []string
	root.PersistentFlags().VisitAll(func(f *pflag.Flag) { global = append(global, f.Name) })
	slices.Sort(global)
	want.Commands[root.Name()] = command{Owner: have.Commands[root.Name()].Owner, Flags: global}
	walk(root, "")
	for _, name := range mcpserver.ToolNames {
		want.Tools[name] = have.Tools[name]
	}
	launched := func(pkg string, fn *ast.FuncDecl) {
		key := pkg + "." + receiver(fn) + fn.Name.Name
		want.Background[key] = tasks{have.Background[key].Owner, want.Background[key].Count + 1}
	}
	scan(t, func(pkg string, fn *ast.FuncDecl) {
		ast.Inspect(fn, func(n ast.Node) bool {
			if _, ok := n.(*ast.GoStmt); ok {
				launched(pkg, fn)
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch {
			case sel.Sel.Name == "Go":
				launched(pkg, fn)
			case (sel.Sel.Name == "HandleFunc" || sel.Sel.Name == "Handle") && len(call.Args) == 2 && (pkg == "relay" || pkg == "gateway"):
				if route := literal(call.Args[0]); route != "" {
					want.Routes[pkg+" "+route] = have.Routes[pkg+" "+route]
				}
			case pkg == "relay" && fn.Name.Name == "Sweep":
				if step := method(sel); step != "" {
					want.Sweep[step] = have.Sweep[step]
				}
			}
			return true
		})
	})
	if len(want.Routes) < 50 || len(want.Sweep) < 15 || len(want.Background) < 10 {
		t.Fatalf("the scan found only %d routes, %d sweep steps and %d background tasks; it no longer matches the code", len(want.Routes), len(want.Sweep), len(want.Background))
	}

	if os.Getenv("UPDATE_INVENTORY") != "" {
		raw, err := json.MarshalIndent(want, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(inventoryFile, append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range want.Commands {
		if old, ok := have.Commands[name]; ok && !slices.Equal(old.Flags, c.Flags) {
			t.Errorf("command %q: flags are %v, the inventory says %v", name, c.Flags, old.Flags)
		}
	}
	owners := func(kind string, got, listed map[string]string) {
		for name, owner := range got {
			if !slices.Contains(areas, owner) {
				t.Errorf("%s %q has owner %q; want one of %v", kind, name, owner, areas)
			}
		}
		for name := range listed {
			if _, ok := got[name]; !ok {
				t.Errorf("%s %q is in the inventory but no longer in the code", kind, name)
			}
		}
	}
	commandOwners := func(cs map[string]command) map[string]string {
		m := map[string]string{}
		for name, c := range cs {
			m[name] = c.Owner
		}
		return m
	}
	owners("command", commandOwners(want.Commands), commandOwners(have.Commands))
	owners("tool", want.Tools, have.Tools)
	owners("route", want.Routes, have.Routes)
	owners("sweep step", want.Sweep, have.Sweep)
	taskOwners := func(ts map[string]tasks) map[string]string {
		m := map[string]string{}
		for name, b := range ts {
			m[name] = b.Owner
		}
		return m
	}
	owners("background task", taskOwners(want.Background), taskOwners(have.Background))
	for name, b := range want.Background {
		if old, ok := have.Background[name]; ok && old.Count != b.Count {
			t.Errorf("background task %q starts %d goroutines, the inventory says %d", name, b.Count, old.Count)
		}
	}
}

func read(t *testing.T) inventory {
	t.Helper()
	var inv inventory
	raw, err := os.ReadFile(inventoryFile)
	if err != nil {
		if os.Getenv("UPDATE_INVENTORY") != "" {
			return inv
		}
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &inv); err != nil {
		t.Fatal(err)
	}
	return inv
}

// scan calls visit for every function in internal/, tests left out.
func scan(t *testing.T, visit func(pkg string, fn *ast.FuncDecl)) {
	t.Helper()
	fset := token.NewFileSet()
	err := filepath.WalkDir("../internal", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				visit(f.Name.Name, fn)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// receiver is "Type." for a method, so methods that share a name stay apart.
func receiver(fn *ast.FuncDecl) string {
	if fn.Recv == nil {
		return ""
	}
	e := fn.Recv.List[0].Type
	if star, ok := e.(*ast.StarExpr); ok {
		e = star.X
	}
	if id, ok := e.(*ast.Ident); ok {
		return id.Name + "."
	}
	return ""
}

// literal is a route pattern: a string, or a string joined with a name.
func literal(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.BasicLit:
		s, _ := strconv.Unquote(e.Value)
		return s
	case *ast.BinaryExpr:
		return literal(e.X) + literal(e.Y)
	case *ast.Ident:
		return "<" + e.Name + ">"
	case *ast.SelectorExpr:
		return "<" + literal(e.X) + "." + e.Sel.Name + ">"
	}
	return ""
}

// method is "name" for s.name(...) and "store.name" for s.store.name(...).
func method(sel *ast.SelectorExpr) string {
	switch x := sel.X.(type) {
	case *ast.Ident:
		if x.Name == "s" {
			return sel.Sel.Name
		}
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok && id.Name == "s" && x.Sel.Name == "store" {
			return "store." + sel.Sel.Name
		}
	}
	return ""
}
