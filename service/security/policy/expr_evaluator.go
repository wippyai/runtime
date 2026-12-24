// SPDX-License-Identifier: MPL-2.0

package policy

import (
	"fmt"
	"maps"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"github.com/wippyai/runtime/api/attrs"
	"github.com/wippyai/runtime/api/security"
)

// Expr 1.18.2 treats tags as replacements for Go field names. Preserve both
// spellings while retaining struct lookup errors for unknown fields.
type exprActor struct {
	Meta       attrs.Bag
	ID         string
	TaggedMeta attrs.Bag `expr:"meta" json:"-"`
	TaggedID   string    `expr:"id" json:"-"`
}

func policyActor(actor security.Actor) exprActor {
	return exprActor{ID: actor.ID, Meta: actor.Meta, TaggedID: actor.ID, TaggedMeta: actor.Meta}
}

// ExprEvaluator compiles and evaluates expr-lang expressions for policy evaluation
type ExprEvaluator struct {
	program    *vm.Program
	expression string
}

// NewExprEvaluator creates a new evaluator with a pre-compiled expression
func NewExprEvaluator(expression string) (*ExprEvaluator, error) {
	if expression == "" {
		return nil, ErrExpressionEmpty
	}

	// Compile expression with AsBool to ensure boolean result
	// Don't specify Env type - let it be dynamic to support map access
	program, err := expr.Compile(expression,
		expr.AsBool(),                  // Expression must evaluate to boolean
		expr.AllowUndefinedVariables(), // Allow dynamic field access
	)
	if err != nil {
		return nil, NewExprCompilationError(err)
	}

	return &ExprEvaluator{
		expression: expression,
		program:    program,
	}, nil
}

// Evaluate runs the compiled expression against the provided environment
// Returns true if the expression evaluates to true, false otherwise
func (e *ExprEvaluator) Evaluate(env map[string]any) (bool, error) {
	if actor, ok := env["actor"].(security.Actor); ok {
		env = maps.Clone(env)
		env["actor"] = policyActor(actor)
	}

	// Run the compiled program
	output, err := vm.Run(e.program, env)
	if err != nil {
		return false, NewExprEvaluationError(err)
	}

	// Type assert to bool
	result, ok := output.(bool)
	if !ok {
		return false, NewExprNotBooleanError(fmt.Sprintf("%T", output))
	}

	return result, nil
}

// Expression returns the original expression string
func (e *ExprEvaluator) Expression() string {
	return e.expression
}
