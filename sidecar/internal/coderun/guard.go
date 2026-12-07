package coderun

import (
	"errors"
	"fmt"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// MaxOpBytes caps what one `*` or `+` may build. Starlark checks sizes only
// against its own 1 GB ceiling, and a single `"ab"*(1<<28)` outruns any
// heap poll, so the operators are rewritten to size-checked builtins before
// the program is compiled (ADR-0090 §4). Lists and tuples count 16 bytes an
// element.
const MaxOpBytes = 16 << 20

const (
	opMul  = "_cm_mul"  // x * y, x *= y
	opAdd  = "_cm_add"  // x + y
	opIAdd = "_cm_iadd" // x += y (a list extends in place, as in Starlark)
)

func guardBuiltins() starlark.StringDict {
	mk := func(name string, f func(x, y starlark.Value) (starlark.Value, error)) *starlark.Builtin {
		return starlark.NewBuiltin(name, func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kw []starlark.Tuple) (starlark.Value, error) {
			if len(args) != 2 || len(kw) != 0 {
				return nil, fmt.Errorf("%s takes two positional arguments", b.Name())
			}
			return f(args[0], args[1])
		})
	}
	return starlark.StringDict{
		opMul: mk(opMul, func(x, y starlark.Value) (starlark.Value, error) {
			if err := checkRepeat(x, y); err != nil {
				return nil, err
			}
			return starlark.Binary(syntax.STAR, x, y)
		}),
		opAdd: mk(opAdd, func(x, y starlark.Value) (starlark.Value, error) {
			if err := checkConcat(x, y); err != nil {
				return nil, err
			}
			return starlark.Binary(syntax.PLUS, x, y)
		}),
		opIAdd: mk(opIAdd, func(x, y starlark.Value) (starlark.Value, error) {
			if err := checkConcat(x, y); err != nil {
				return nil, err
			}
			if l, ok := x.(*starlark.List); ok {
				if it, ok := y.(starlark.Iterable); ok { // list += iterable extends x in place
					var items []starlark.Value // taken first: l += l must double, not loop
					iter := it.Iterate()
					var v starlark.Value
					for iter.Next(&v) {
						items = append(items, v)
					}
					iter.Done()
					for _, v := range items {
						if err := l.Append(v); err != nil {
							return nil, err
						}
					}
					return l, nil
				}
			}
			return starlark.Binary(syntax.PLUS, x, y)
		}),
	}
}

var errTooLarge = errors.New("result too large")

// weight is the bytes one element of a sized value costs; ok is false for
// values `*` and `+` cannot grow (numbers, dicts...).
func sized(v starlark.Value) (n, weight int64, ok bool) {
	switch x := v.(type) {
	case starlark.String:
		return int64(len(x)), 1, true
	case starlark.Bytes:
		return int64(len(x)), 1, true
	case *starlark.List:
		return int64(x.Len()), 16, true
	case starlark.Tuple:
		return int64(len(x)), 16, true
	}
	return 0, 0, false
}

func checkRepeat(x, y starlark.Value) error {
	n, w, ok := sized(x)
	k, isInt := y.(starlark.Int)
	if !ok || !isInt {
		n, w, ok = sized(y) // n * "ab"
		k, isInt = x.(starlark.Int)
		if !ok || !isInt {
			return nil // numbers, or a type error Binary will report
		}
	}
	times, fits := k.Int64()
	if !fits {
		if n == 0 || k.Sign() < 0 {
			return nil
		}
		return fmt.Errorf("%w: repetition by %s exceeds the %d byte limit", errTooLarge, k, MaxOpBytes)
	}
	if times <= 0 || n == 0 {
		return nil
	}
	if times > MaxOpBytes/(n*w) { // n*w >= 1
		return fmt.Errorf("%w: repetition would build more than the %d byte limit", errTooLarge, MaxOpBytes)
	}
	return nil
}

func checkConcat(x, y starlark.Value) error {
	a, w, ok := sized(x)
	b, w2, ok2 := sized(y)
	if !ok || !ok2 {
		return nil
	}
	if a*w+b*w2 > MaxOpBytes {
		return fmt.Errorf("%w: concatenation would build more than the %d byte limit", errTooLarge, MaxOpBytes)
	}
	return nil
}

// guardFile rewrites every `*` and `+` (and `*=`, `+=`) in the file into a
// call of a size-checked builtin, keeping the original positions.
func guardFile(f *syntax.File) error {
	g := &guard{}
	f.Stmts = g.stmts(f.Stmts)
	return g.err
}

type guard struct{ err error }

func call(fn string, pos syntax.Position, args ...syntax.Expr) syntax.Expr {
	return &syntax.CallExpr{Fn: &syntax.Ident{NamePos: pos, Name: fn}, Lparen: pos, Args: args, Rparen: pos}
}

func (g *guard) stmts(ss []syntax.Stmt) []syntax.Stmt {
	for _, s := range ss {
		g.stmt(s)
	}
	return ss
}

func (g *guard) stmt(s syntax.Stmt) {
	switch s := s.(type) {
	case *syntax.ExprStmt:
		s.X = g.expr(s.X)
	case *syntax.IfStmt:
		s.Cond = g.expr(s.Cond)
		g.stmts(s.True)
		g.stmts(s.False)
	case *syntax.AssignStmt:
		s.LHS = g.expr(s.LHS)
		s.RHS = g.expr(s.RHS)
		if s.Op == syntax.PLUS_EQ || s.Op == syntax.STAR_EQ {
			if !pure(s.LHS) {
				g.fail(s.OpPos, "augmented assignment needs a plain target (a name, x[k] or x.f with simple parts); write x = x + y")
				return
			}
			fn := opIAdd
			if s.Op == syntax.STAR_EQ {
				fn = opMul
			}
			s.RHS = call(fn, s.OpPos, s.LHS, s.RHS)
			s.Op = syntax.EQ
		}
	case *syntax.DefStmt:
		g.exprs(s.Params)
		g.stmts(s.Body)
	case *syntax.ForStmt:
		s.X = g.expr(s.X)
		g.stmts(s.Body)
	case *syntax.WhileStmt:
		s.Cond = g.expr(s.Cond)
		g.stmts(s.Body)
	case *syntax.ReturnStmt:
		if s.Result != nil {
			s.Result = g.expr(s.Result)
		}
	}
}

func (g *guard) fail(pos syntax.Position, msg string) {
	if g.err == nil {
		g.err = fmt.Errorf("%s:%d:%d: %s", pos.Filename(), pos.Line, pos.Col, msg)
	}
}

func (g *guard) exprs(es []syntax.Expr) {
	for i, e := range es {
		es[i] = g.expr(e)
	}
}

func (g *guard) expr(e syntax.Expr) syntax.Expr {
	switch e := e.(type) {
	case nil:
		return nil
	case *syntax.BinaryExpr:
		e.X = g.expr(e.X)
		e.Y = g.expr(e.Y)
		switch e.Op {
		case syntax.STAR:
			return call(opMul, e.OpPos, e.X, e.Y)
		case syntax.PLUS:
			return call(opAdd, e.OpPos, e.X, e.Y)
		}
	case *syntax.UnaryExpr:
		e.X = g.expr(e.X)
	case *syntax.ParenExpr:
		e.X = g.expr(e.X)
	case *syntax.CallExpr:
		e.Fn = g.expr(e.Fn)
		g.exprs(e.Args)
	case *syntax.DotExpr:
		e.X = g.expr(e.X)
	case *syntax.IndexExpr:
		e.X = g.expr(e.X)
		e.Y = g.expr(e.Y)
	case *syntax.SliceExpr:
		e.X = g.expr(e.X)
		e.Lo, e.Hi, e.Step = g.expr(e.Lo), g.expr(e.Hi), g.expr(e.Step)
	case *syntax.CondExpr:
		e.Cond, e.True, e.False = g.expr(e.Cond), g.expr(e.True), g.expr(e.False)
	case *syntax.ListExpr:
		g.exprs(e.List)
	case *syntax.TupleExpr:
		g.exprs(e.List)
	case *syntax.DictExpr:
		g.exprs(e.List)
	case *syntax.DictEntry:
		e.Key, e.Value = g.expr(e.Key), g.expr(e.Value)
	case *syntax.LambdaExpr:
		g.exprs(e.Params)
		e.Body = g.expr(e.Body)
	case *syntax.Comprehension:
		e.Body = g.expr(e.Body)
		for _, c := range e.Clauses {
			switch c := c.(type) {
			case *syntax.ForClause:
				c.X = g.expr(c.X)
			case *syntax.IfClause:
				c.Cond = g.expr(c.Cond)
			}
		}
	}
	return e
}

// pure reports whether evaluating e twice is the same as once: names,
// literals and selections or indexes of those.
func pure(e syntax.Expr) bool {
	switch e := e.(type) {
	case *syntax.Ident, *syntax.Literal:
		return true
	case *syntax.DotExpr:
		return pure(e.X)
	case *syntax.IndexExpr:
		return pure(e.X) && pure(e.Y)
	}
	return false
}
