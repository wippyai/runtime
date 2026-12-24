// SPDX-License-Identifier: MPL-2.0

package rules

import (
	"github.com/wippyai/go-lua/compiler/ast"
	"github.com/wippyai/go-lua/compiler/cfg"
	"github.com/wippyai/runtime/runtime/lua/code/lint"
)

func init() {
	lint.Register(&NoUndefinedNames{})
}

// NoUndefinedNames detects reads of names that are neither declared in the
// chunk, assigned there as globals, provided by the environment nor imported by
// the entry. Such a read is nil at run time.
type NoUndefinedNames struct{}

func (r *NoUndefinedNames) Meta() lint.RuleMeta {
	return lint.RuleMeta{
		Name:            "no-undefined-names",
		Code:            "W0008",
		DiagCode:        lint.LintW0008,
		Title:           "undefined name",
		Description:     "A name read in a chunk should be declared in it or provided by the environment; otherwise it is nil",
		DefaultSeverity: lint.SeverityWarning,
		Category:        "correctness",
	}
}

func (r *NoUndefinedNames) Check(ctx *lint.Context) {
	if ctx.CFG == nil {
		return
	}

	bindings := ctx.CFG.Bindings()
	if bindings == nil {
		return
	}

	var reads []*ast.IdentExpr
	assigned := make(map[cfg.SymbolID]bool)
	types := make(map[string]bool)
	walkIdents(ctx.AST, identVisitor{
		read: func(ident *ast.IdentExpr) { reads = append(reads, ident) },
		write: func(ident *ast.IdentExpr) {
			if sym, ok := bindings.SymbolOf(ident); ok {
				assigned[sym] = true
			}
		},
		typ: func(name string) { types[name] = true },
	})

	for _, ident := range reads {
		sym, ok := bindings.SymbolOf(ident)
		if !ok || assigned[sym] {
			continue
		}
		if kind, ok := bindings.Kind(sym); !ok || kind != cfg.SymbolGlobal {
			continue
		}
		if _, known := ctx.LookupSymbol(ident.Value); known || types[ident.Value] {
			continue
		}
		if _, imported := ctx.Imports[ident.Value]; imported {
			continue
		}
		if _, known := ctx.Scope.LookupValueType(ident.Value); known {
			continue
		}
		ctx.Reportf(ident, lint.SeverityWarning, "undefined name '%s'", ident.Value)
	}
}
