package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Gate is a boolean-style feature-gate mimir read by consensus code.
type Gate struct {
	// Key is the mimir key as the code reads it (ConstantName or literal).
	Key string
	// Default is the value regression tests run with when no suite sets the
	// mimir: the mocknet override if there is one, else the v1 constant, else
	// -1 (an unset mimir) for keys that have no constant.
	Default int64
	// MainnetDefault is the v1 constant (mainnet/stagenet build), or -1.
	MainnetDefault int64
	// HasConstant is true when the key is a ConstantName with an int64
	// default, so a mocknet env override replaces the constant itself.
	HasConstant bool
	// Readers lists "file:line" of the reads found, for the report.
	Readers []string
}

// On reports whether a gate value enables the gated behaviour. Mimirs are
// unset at -1 and every gate in x/thorchain treats a value <= 0 as off.
func On(v int64) bool { return v > 0 }

// gateName matches the names of boolean-style gates: switches that turn a
// feature, a guard or a halt on and off, rather than tune a quantity. Mimir
// keys are case-insensitive (some code reads "HALTSIGNING").
var gateName = regexp.MustCompile(`(?i)^(Enable|Disable|Halt|Pause|Stop|Allow|Burn|Manual)|(Enabled|Disabled|Halt|Halted|Paused|Permissionless|Guard)$`)

// IsGateName reports whether a mimir key names a boolean-style gate.
func IsGateName(key string) bool { return gateName.MatchString(key) }

// isSwitchDefault reports whether a default value is that of a switch: unset
// (-1), off (0) or on (1). Gate-named keys with other defaults, such as the
// PauseOnSlashThreshold amount, are quantities and are skipped.
func isSwitchDefault(v int64) bool { return v >= -1 && v <= 1 }

// mimirReaders are the keeper methods whose key argument names a mimir.
var mimirReaders = map[string]bool{
	"GetConfigInt64": true,
	"GetMimir":       true,
}

// constants describes the parts of the constants package the scan needs.
type constantsInfo struct {
	names    map[string]bool   // every ConstantName
	v1       map[string]int64  // constants_v1.go int64 defaults
	mocknet  map[string]int64  // constants_mocknet.go int64 overrides
	strConst map[string]string // string consts (MimirKey*, ...) by identifier
}

// loadConstants parses the constants package source. It reads the files
// directly instead of importing the package so the result does not depend on
// the build tag the tool runs under: regression tests always run the mocknet
// build, so mocknet overrides are what the suites see.
func loadConstants(root string) (*constantsInfo, error) {
	ci := &constantsInfo{
		names:    map[string]bool{},
		v1:       map[string]int64{},
		mocknet:  map[string]int64{},
		strConst: map[string]string{},
	}
	fset := token.NewFileSet()
	dir := filepath.Join(root, "constants")
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return nil, err
		}
		base := filepath.Base(path)
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			// iota block of ConstantName values
			var iotaType string
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				if id, ok := vs.Type.(*ast.Ident); ok {
					iotaType = id.Name
				}
				for i, name := range vs.Names {
					if iotaType == "ConstantName" {
						ci.names[name.Name] = true
						continue
					}
					if i < len(vs.Values) {
						if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if s, err := strconv.Unquote(lit.Value); err == nil {
								ci.strConst[name.Name] = s
							}
						}
					}
				}
			}
		}
		switch base {
		case "constants_v1.go":
			collectInt64Map(f, "int64values", ci.v1)
		case "constants_mocknet.go":
			collectInt64Map(f, "int64Overrides", ci.mocknet)
		}
	}
	if len(ci.names) == 0 || len(ci.v1) == 0 {
		return nil, fmt.Errorf("found no constants in %s", dir)
	}
	return ci, nil
}

// collectInt64Map finds the composite literal assigned to field or variable
// `name` and records its ConstantName: int64 entries.
func collectInt64Map(f *ast.File, name string, out map[string]int64) {
	ast.Inspect(f, func(n ast.Node) bool {
		var lit *ast.CompositeLit
		switch x := n.(type) {
		case *ast.KeyValueExpr: // struct field: int64values: map[...]{...}
			if id, ok := x.Key.(*ast.Ident); ok && id.Name == name {
				lit, _ = x.Value.(*ast.CompositeLit)
			}
		case *ast.AssignStmt: // int64Overrides = map[...]{...}
			for i, lhs := range x.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && id.Name == name && i < len(x.Rhs) {
					lit, _ = x.Rhs[i].(*ast.CompositeLit)
				}
			}
		}
		if lit == nil {
			return true
		}
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok {
				continue
			}
			if v, ok := evalInt(kv.Value); ok {
				out[key.Name] = v
			}
		}
		return false
	})
}

// evalInt folds the integer expressions constants files use (literals with
// underscores, unary minus, and products like 720 * 6).
func evalInt(e ast.Expr) (int64, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.INT {
			return 0, false
		}
		v, err := strconv.ParseInt(strings.ReplaceAll(x.Value, "_", ""), 0, 64)
		return v, err == nil
	case *ast.ParenExpr:
		return evalInt(x.X)
	case *ast.UnaryExpr:
		v, ok := evalInt(x.X)
		if x.Op == token.SUB {
			return -v, ok
		}
		return v, ok && x.Op == token.ADD
	case *ast.BinaryExpr:
		a, okA := evalInt(x.X)
		b, okB := evalInt(x.Y)
		if !okA || !okB {
			return 0, false
		}
		switch x.Op {
		case token.MUL:
			return a * b, true
		case token.ADD:
			return a + b, true
		case token.SUB:
			return a - b, true
		}
	}
	return 0, false
}

// scanGates walks the consensus modules' (x/) non-test Go code and returns every
// boolean-style gate it reads, sorted by key. A gate is read when a
// constants.<Name> with a gate-style name appears anywhere in the code (this
// also catches keeper wrappers such as AdvSwapQueueEnabled), or when a
// GetConfigInt64/GetMimir call names the key as a string constant or literal.
// A bare identifier is resolved when it names a string const declared in the
// same file. Keys built at runtime (fmt.Sprintf templates, GetMimirWithRef
// per-chain/per-asset keys) and keys held in variables are skipped.
func scanGates(root string, ci *constantsInfo) ([]Gate, error) {
	fset := token.NewFileSet()
	gates := map[string]*Gate{}
	add := func(key string, pos token.Pos) {
		if !IsGateName(key) {
			return
		}
		if ci.names[key] && (!isSwitchDefault(ci.v1[key]) || !isSwitchDefault(mocknetOr(ci, key))) {
			return
		}
		g, ok := gates[NormKey(key)]
		if !ok {
			def, mainnet, hasConst := int64(-1), int64(-1), false
			if ci.names[key] {
				if v, ok := ci.v1[key]; ok {
					def, mainnet = v, v
					hasConst = true
				}
				if v, ok := ci.mocknet[key]; ok {
					def = v
				}
			}
			g = &Gate{Key: key, Default: def, MainnetDefault: mainnet, HasConstant: hasConst}
			gates[NormKey(key)] = g
		}
		p := fset.Position(pos)
		rel, err := filepath.Rel(root, p.Filename)
		if err != nil {
			rel = p.Filename
		}
		g.Readers = append(g.Readers, fmt.Sprintf("%s:%d", filepath.ToSlash(rel), p.Line))
	}

	walkRoot := filepath.Join(root, "x")
	err := filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") ||
			strings.HasSuffix(name, ".pb.go") || strings.HasSuffix(name, ".pb.gw.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				// constants.<ConstantName>
				if pkg, ok := x.X.(*ast.Ident); ok && pkg.Name == "constants" && ci.names[x.Sel.Name] {
					add(x.Sel.Name, x.Pos())
				}
			case *ast.CallExpr:
				sel, ok := x.Fun.(*ast.SelectorExpr)
				if !ok || !mimirReaders[sel.Sel.Name] || len(x.Args) < 2 {
					return true
				}
				switch k := x.Args[1].(type) {
				case *ast.BasicLit:
					if s, err := strconv.Unquote(k.Value); err == nil && k.Kind == token.STRING {
						add(s, k.Pos())
					}
				case *ast.SelectorExpr:
					if pkg, ok := k.X.(*ast.Ident); ok && pkg.Name == "constants" {
						if s, ok := ci.strConst[k.Sel.Name]; ok {
							add(s, k.Pos())
						}
					}
				case *ast.Ident:
					// a local or package-level string constant in the same file
					if s, ok := identStringConst(k); ok {
						add(s, k.Pos())
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	out := make([]Gate, 0, len(gates))
	for _, g := range gates {
		sort.Strings(g.Readers)
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// identStringConst resolves an identifier the parser bound to a const
// declared in the same file with a string literal value, such as
// `const StopSolvencyCheckKey = "StopSolvencyCheck"`. Variables, parameters
// and consts declared in other files are not resolved.
func identStringConst(id *ast.Ident) (string, bool) {
	if id.Obj == nil || id.Obj.Kind != ast.Con {
		return "", false
	}
	vs, ok := id.Obj.Decl.(*ast.ValueSpec)
	if !ok {
		return "", false
	}
	for i, name := range vs.Names {
		if name.Name != id.Name || i >= len(vs.Values) {
			continue
		}
		lit, ok := vs.Values[i].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(lit.Value)
		return s, err == nil
	}
	return "", false
}

// mocknetOr returns the mocknet override of a constant, else its v1 value.
func mocknetOr(ci *constantsInfo, key string) int64 {
	if v, ok := ci.mocknet[key]; ok {
		return v
	}
	return ci.v1[key]
}
