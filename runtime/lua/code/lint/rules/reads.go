// SPDX-License-Identifier: MPL-2.0

package rules

import (
	"github.com/wippyai/go-lua/compiler/ast"
	"github.com/wippyai/go-lua/compiler/bind"
	"github.com/wippyai/go-lua/compiler/cfg"
)

// collectReads walks the AST and returns the set of symbol IDs that appear in read position.
func collectReads(stmts []ast.Stmt, bindings *bind.BindingTable) map[cfg.SymbolID]bool {
	reads := make(map[cfg.SymbolID]bool)
	walkIdents(stmts, identVisitor{read: func(ident *ast.IdentExpr) {
		if sym, ok := bindings.SymbolOf(ident); ok {
			reads[sym] = true
		}
	}})
	return reads
}

// identVisitor receives the identifiers of a walk by position. A nil callback
// ignores its position.
type identVisitor struct {
	read  func(*ast.IdentExpr) // the value of the name is used
	write func(*ast.IdentExpr) // an assignment or function definition sets the name
	typ   func(name string)    // a type or interface definition declares the name
}

func (v identVisitor) visitRead(ident *ast.IdentExpr) {
	if v.read != nil {
		v.read(ident)
	}
}

func (v identVisitor) visitWrite(ident *ast.IdentExpr) {
	if v.write != nil {
		v.write(ident)
	}
}

func (v identVisitor) visitType(name string) {
	if v.typ != nil {
		v.typ(name)
	}
}

// walkIdents walks the AST and hands every identifier to the visitor.
func walkIdents(stmts []ast.Stmt, v identVisitor) {
	for _, stmt := range stmts {
		walkIdentsStmt(stmt, v)
	}
}

func walkIdentsStmt(stmt ast.Stmt, v identVisitor) {
	if stmt == nil {
		return
	}

	switch s := stmt.(type) {
	case *ast.AssignStmt:
		// LHS: top-level IdentExpr is a write, but AttrGetExpr.Object is a read
		for _, lhs := range s.Lhs {
			walkIdentsLHS(lhs, v)
		}
		// RHS: all expressions are reads
		for _, rhs := range s.Rhs {
			walkIdentsExpr(rhs, v)
		}

	case *ast.LocalAssignStmt:
		// LHS names are writes (declarations), RHS expressions are reads
		for _, expr := range s.Exprs {
			walkIdentsExpr(expr, v)
		}

	case *ast.FuncCallStmt:
		walkIdentsExpr(s.Expr, v)

	case *ast.DoBlockStmt:
		for _, child := range s.Stmts {
			walkIdentsStmt(child, v)
		}

	case *ast.WhileStmt:
		walkIdentsExpr(s.Condition, v)
		for _, child := range s.Stmts {
			walkIdentsStmt(child, v)
		}

	case *ast.RepeatStmt:
		for _, child := range s.Stmts {
			walkIdentsStmt(child, v)
		}
		walkIdentsExpr(s.Condition, v)

	case *ast.IfStmt:
		walkIdentsExpr(s.Condition, v)
		for _, child := range s.Then {
			walkIdentsStmt(child, v)
		}
		for _, child := range s.Else {
			walkIdentsStmt(child, v)
		}

	case *ast.NumberForStmt:
		walkIdentsExpr(s.Init, v)
		walkIdentsExpr(s.Limit, v)
		if s.Step != nil {
			walkIdentsExpr(s.Step, v)
		}
		for _, child := range s.Stmts {
			walkIdentsStmt(child, v)
		}

	case *ast.GenericForStmt:
		for _, expr := range s.Exprs {
			walkIdentsExpr(expr, v)
		}
		for _, child := range s.Stmts {
			walkIdentsStmt(child, v)
		}

	case *ast.FuncDefStmt:
		if s.Name != nil && s.Name.Receiver == nil {
			if ident, ok := s.Name.Func.(*ast.IdentExpr); ok {
				v.visitWrite(ident)
			}
		}
		if s.Func != nil {
			for _, child := range s.Func.Stmts {
				walkIdentsStmt(child, v)
			}
		}

	case *ast.TypeDefStmt:
		v.visitType(s.Name)

	case *ast.InterfaceDefStmt:
		v.visitType(s.Name)

	case *ast.ReturnStmt:
		for _, expr := range s.Exprs {
			walkIdentsExpr(expr, v)
		}
	}
}

// walkIdentsLHS handles the left-hand side of an assignment.
// Top-level IdentExpr is a write (skip it), but AttrGetExpr.Object is a read.
func walkIdentsLHS(expr ast.Expr, v identVisitor) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *ast.IdentExpr:
		v.visitWrite(e)
	case *ast.AttrGetExpr:
		// t.x = val -> t is read; t[k] = val -> both t and k are reads
		walkIdentsExpr(e.Object, v)
		walkIdentsExpr(e.Key, v)
	default:
		walkIdentsExpr(expr, v)
	}
}

func walkIdentsExpr(expr ast.Expr, v identVisitor) {
	if expr == nil {
		return
	}

	switch e := expr.(type) {
	case *ast.IdentExpr:
		v.visitRead(e)

	case *ast.FuncCallExpr:
		walkIdentsExpr(e.Func, v)
		walkIdentsExpr(e.Receiver, v)
		for _, arg := range e.Args {
			walkIdentsExpr(arg, v)
		}

	case *ast.AttrGetExpr:
		walkIdentsExpr(e.Object, v)
		walkIdentsExpr(e.Key, v)

	case *ast.TableExpr:
		for _, field := range e.Fields {
			walkIdentsExpr(field.Key, v)
			walkIdentsExpr(field.Value, v)
		}

	case *ast.FunctionExpr:
		for _, child := range e.Stmts {
			walkIdentsStmt(child, v)
		}

	case *ast.LogicalOpExpr:
		walkIdentsExpr(e.Lhs, v)
		walkIdentsExpr(e.Rhs, v)

	case *ast.RelationalOpExpr:
		walkIdentsExpr(e.Lhs, v)
		walkIdentsExpr(e.Rhs, v)

	case *ast.ArithmeticOpExpr:
		walkIdentsExpr(e.Lhs, v)
		walkIdentsExpr(e.Rhs, v)

	case *ast.StringConcatOpExpr:
		walkIdentsExpr(e.Lhs, v)
		walkIdentsExpr(e.Rhs, v)

	case *ast.UnaryMinusOpExpr:
		walkIdentsExpr(e.Expr, v)

	case *ast.UnaryNotOpExpr:
		walkIdentsExpr(e.Expr, v)

	case *ast.UnaryLenOpExpr:
		walkIdentsExpr(e.Expr, v)

	case *ast.UnaryBNotOpExpr:
		walkIdentsExpr(e.Expr, v)

	case *ast.CastExpr:
		walkIdentsExpr(e.Expr, v)

	case *ast.NonNilAssertExpr:
		walkIdentsExpr(e.Expr, v)
	}
}
