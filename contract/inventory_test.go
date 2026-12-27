// Package contract holds what two tincan programs must agree on: the
// comparison suites in Python, and the inventory of everything the Go
// program does, so no part is missed when it moves to another program.
package contract

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/mvanhorn/agent-tincan/internal/cli"
	"github.com/mvanhorn/agent-tincan/internal/mcpserver"
)

// areas are the parts of the program that are ported apart. Each has its own
// file in inventory/, and in differences/, suites/ and ../blood/areas/ when it
// has something there, so that work on one touches no other's files.
var areas = []string{"client", "claude", "team", "relay", "gateway", "local_agents", "t3", "setup", "admin"}

// newEntries is where UPDATE_INVENTORY=1 puts what no area lists yet.
const newEntries = "inventory/new.json"

// inventory is what one area owns. A command lists its flags too, so a new
// flag needs a decision like a new command.
type inventory struct {
	Commands   map[string][]string `json:"commands,omitempty"` // "tincan" lists the global flags
	Tools      []string            `json:"tools,omitempty"`
	Routes     []string            `json:"routes,omitempty"`
	Sweep      []string            `json:"sweep,omitempty"`
	Background map[string]int      `json:"background,omitempty"` // how many goroutines a function starts
	Timed      map[string]int      `json:"timed,omitempty"`      // what runs on a timer, or once when the relay starts
}

// entries are an inventory's as "kind name", with what must match: a command's
// flags, or a count.
func (inv inventory) entries() map[string]string {
	all := map[string]string{}
	for name, flags := range inv.Commands {
		all["command "+name] = strings.Join(flags, " ")
	}
	for kind, names := range map[string][]string{"tool ": inv.Tools, "route ": inv.Routes, "sweep step ": inv.Sweep} {
		for _, name := range names {
			all[kind+name] = ""
		}
	}
	for kind, counts := range map[string]map[string]int{"background task ": inv.Background, "timed work ": inv.Timed} {
		for name, n := range counts {
			all[kind+name] = strconv.Itoa(n)
		}
	}
	return all
}

// TestInventory fails when the program gains or loses a command, flag, MCP
// tool, HTTP route, relay sweep step, background task or timed work that is
// not in exactly one area's file in inventory/. Run it with UPDATE_INVENTORY=1
// to bring the files up to date, then move each entry in inventory/new.json to
// its area's file.
func TestInventory(t *testing.T) {
	have := fromCode(t)
	entries := have.entries()
	owner := map[string]string{}
	for _, path := range glob(t, "inventory/*.json") {
		area := areaOf(t, path)
		inv := read(t, path)
		if os.Getenv("UPDATE_INVENTORY") != "" {
			inv = inv.updated(have)
			write(t, path, inv)
		}
		for name, detail := range inv.entries() {
			if other, ok := owner[name]; ok {
				t.Errorf("%s is listed by two areas, %s and %s", name, other, area)
			}
			owner[name] = area
			if now, ok := entries[name]; !ok {
				t.Errorf("%s is in %s but no longer in the code", name, path)
			} else if now != detail {
				t.Errorf("%s: the code has [%s], %s says [%s]", name, now, path, detail)
			}
		}
	}
	unowned := false
	for name := range entries {
		if owner[name] == "" {
			unowned = true
			t.Errorf("%s is listed by no area; add it to one of inventory/*.json", name)
		}
	}
	if unowned && os.Getenv("UPDATE_INVENTORY") != "" {
		write(t, newEntries, have.without(owner))
	}
}

// TestBloodCommands fails when an area's command table in ../blood/areas has a
// command that another area owns, so no command is in two tables.
func TestBloodCommands(t *testing.T) {
	row := regexp.MustCompile(`(?m)^\s*"([^"]+)" => \.Some\(tincan\.Shape `)
	found := 0
	for _, path := range glob(t, "../blood/areas/*.blood") {
		area := areaOf(t, path)
		own := read(t, "inventory/"+area+".json").Commands
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(raw), "tincan.Shape {"); n != len(row.FindAllString(string(raw), -1)) {
			t.Errorf("%s: %d shapes, but not each on a line of its own that starts with one command's name", path, n)
		}
		for _, m := range row.FindAllStringSubmatch(string(raw), -1) {
			found++
			if _, ok := own[m[1]]; !ok {
				t.Errorf("%s has %q, which inventory/%s.json does not list", path, m[1], area)
			}
		}
	}
	if found < 30 {
		t.Errorf("found only %d commands in ../blood/areas; the test no longer matches the tables", found)
	}
}

// TestSuites fails when a comparison suite, or a case of one that is shared by
// areas, is run by two areas or by none.
func TestSuites(t *testing.T) {
	owner := map[string]string{}
	parts := map[string][]string{} // the cases areas name of a suite
	take := func(what, area string) {
		if other, ok := owner[what]; ok {
			t.Errorf("%s is run by two areas, %s and %s", what, other, area)
		}
		owner[what] = area
	}
	for _, path := range glob(t, "suites/*") {
		area := areaOf(t, path)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for line := range strings.Lines(string(raw)) {
			words := strings.Fields(line)
			if len(words) == 0 {
				t.Errorf("%s has an empty line", path)
				continue
			}
			// run.sh keeps one result for each suite of an area.
			if seen[words[0]] {
				t.Errorf("%s names %s on two lines; put its cases on one", path, words[0])
			}
			seen[words[0]] = true
			if len(words) == 1 {
				take(words[0], area)
			}
			for _, c := range words[1:] {
				take(words[0]+" "+c, area)
				parts[words[0]] = append(parts[words[0]], c)
			}
		}
	}
	files := glob(t, "*_contract.py")
	files = append(files, glob(t, "*/*_contract.py")...)
	for _, path := range files {
		suite := strings.TrimSuffix(filepath.ToSlash(path), "_contract.py")
		// run.sh runs upgrade with programs of its own. `make sqlite-contract`
		// runs sqlite and `make shared-contract` runs shared: they compare
		// parts of the program, not its commands.
		if suite == "upgrade" || suite == "sqlite" || suite == "shared" {
			continue
		}
		whole, listed := owner[suite], parts[suite]
		delete(parts, suite)
		delete(owner, suite)
		if len(listed) == 0 {
			if whole == "" {
				t.Errorf("no area runs %s; name it in one of suites/*", path)
			}
			continue
		}
		if whole != "" {
			t.Errorf("%s is run whole by %s and in part by others", path, whole)
		}
		cases := casesOf(t, path)
		for _, c := range cases {
			if owner[suite+" "+c] == "" {
				t.Errorf("no area runs the case %s of %s", c, path)
			}
		}
		for _, c := range listed {
			if !slices.Contains(cases, c) {
				t.Errorf("%s of %s runs the case %s, which it does not have", owner[suite+" "+c], path, c)
			}
			delete(owner, suite+" "+c)
		}
	}
	for what, area := range owner {
		t.Errorf("suites/%s names %s, which does not exist", area, what)
	}
}

// casesOf reads the names a suite loops over in "for x in [...]:".
func casesOf(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^for \w+ in \[([\w, ]+)\]:$`).FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatalf("%s has no list of cases", path)
	}
	return strings.Split(m[1], ", ")
}

// TestDifferences fails when a deliberate difference is listed twice, or by
// what is not an area.
func TestDifferences(t *testing.T) {
	owner := map[string]string{}
	for _, path := range glob(t, "differences/*.md") {
		area := areaOf(t, path)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, list, ok := strings.Cut(string(raw), "\n- ")
		if !ok {
			t.Errorf("%s lists no difference", path)
		}
		for entry := range strings.SplitSeq(list, "\n- ") {
			entry = strings.Join(strings.Fields(entry), " ")
			if other, ok := owner[entry]; ok {
				t.Errorf("%q is listed by %s and %s", entry, other, area)
			}
			owner[entry] = area
		}
	}
}

// glob is the files that match pattern.
func glob(t *testing.T, pattern string) []string {
	t.Helper()
	paths, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

// areaOf is the area a file is named after.
func areaOf(t *testing.T, path string) string {
	t.Helper()
	area, _, _ := strings.Cut(filepath.Base(path), ".")
	if !slices.Contains(areas, area) {
		t.Errorf("%s is named after no area; want one of %v", path, areas)
	}
	return area
}

// fromCode is all the Go program does, whoever owns it.
func fromCode(t *testing.T) inventory {
	t.Helper()
	have := inventory{Commands: map[string][]string{}, Background: map[string]int{}, Timed: map[string]int{}}
	flagsOf := func(fs *pflag.FlagSet) []string {
		flags := []string{}
		fs.VisitAll(func(f *pflag.Flag) { flags = append(flags, f.Name) })
		slices.Sort(flags)
		return flags
	}
	var walk func(c *cobra.Command, prefix string)
	walk = func(c *cobra.Command, prefix string) {
		for _, sub := range c.Commands() {
			name := prefix + sub.Name()
			have.Commands[name] = flagsOf(sub.LocalFlags())
			walk(sub, name+" ")
		}
	}
	root := cli.Root()
	have.Commands[root.Name()] = flagsOf(root.PersistentFlags())
	walk(root, "")
	have.Tools = slices.Clone(mcpserver.ToolNames)
	scan(t, func(pkg string, fn *ast.FuncDecl) {
		in := pkg + "." + receiver(fn) + fn.Name.Name
		ast.Inspect(fn, func(n ast.Node) bool {
			if _, ok := n.(*ast.GoStmt); ok {
				have.Background[in]++
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			// What a restarted relay takes up again.
			if id, ok := call.Fun.(*ast.Ident); ok && strings.HasPrefix(id.Name, "resume") {
				have.Timed[in+" at start: "+id.Name]++
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			on, _ := sel.X.(*ast.Ident)
			timer := on != nil && on.Name == "time"
			switch {
			case sel.Sel.Name == "Go":
				have.Background[in]++
			case timer && sel.Sel.Name == "NewTicker":
				have.Timed[in+" every "+types.ExprString(call.Args[0])]++
			case timer && sel.Sel.Name == "AfterFunc":
				have.Timed[in+" after "+types.ExprString(call.Args[0])]++
			case (sel.Sel.Name == "HandleFunc" || sel.Sel.Name == "Handle") && len(call.Args) == 2 && (pkg == "relay" || pkg == "gateway"):
				if route := literal(call.Args[0]); route != "" {
					have.Routes = append(have.Routes, pkg+" "+route)
				}
			case pkg == "relay" && fn.Name.Name == "Sweep":
				if step := method(sel); step != "" {
					have.Sweep = append(have.Sweep, step)
				}
			}
			return true
		})
	})
	for _, names := range []*[]string{&have.Tools, &have.Routes, &have.Sweep} {
		slices.Sort(*names)
		*names = slices.Compact(*names)
	}
	if len(have.Routes) < 50 || len(have.Sweep) < 15 || len(have.Background) < 10 || len(have.Timed) < 10 {
		t.Fatalf("the scan found only %d routes, %d sweep steps, %d background tasks and %d of timed work; it no longer matches the code", len(have.Routes), len(have.Sweep), len(have.Background), len(have.Timed))
	}
	return have
}

// filter is the entries of inv that keep says yes to, by "kind name".
func (inv inventory) filter(keep func(name string) bool) inventory {
	inv.Commands, inv.Background, inv.Timed = maps.Clone(inv.Commands), maps.Clone(inv.Background), maps.Clone(inv.Timed)
	maps.DeleteFunc(inv.Commands, func(name string, _ []string) bool { return !keep("command " + name) })
	maps.DeleteFunc(inv.Background, func(name string, _ int) bool { return !keep("background task " + name) })
	maps.DeleteFunc(inv.Timed, func(name string, _ int) bool { return !keep("timed work " + name) })
	of := func(kind string, names []string) []string {
		return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !keep(kind + name) })
	}
	inv.Tools, inv.Routes, inv.Sweep = of("tool ", inv.Tools), of("route ", inv.Routes), of("sweep step ", inv.Sweep)
	return inv
}

// updated is the entries of inv as the code has them now.
func (inv inventory) updated(code inventory) inventory {
	listed := inv.entries()
	return code.filter(func(name string) bool { _, ok := listed[name]; return ok })
}

// without is the entries of inv that have no owner.
func (inv inventory) without(owner map[string]string) inventory {
	return inv.filter(func(name string) bool { return owner[name] == "" })
}

func read(t *testing.T, path string) inventory {
	t.Helper()
	var inv inventory
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &inv); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return inv
}

func write(t *testing.T, path string, inv inventory) {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(inv); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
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
