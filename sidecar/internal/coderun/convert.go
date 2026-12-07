package coderun

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"

	"go.starlark.net/starlark"
)

// toStar converts decoded JSON into Starlark values.
func toStar(v any) starlark.Value {
	switch x := v.(type) {
	case nil:
		return starlark.None
	case bool:
		return starlark.Bool(x)
	case json.Number:
		if i, ok := new(big.Int).SetString(x.String(), 10); ok {
			return starlark.MakeBigInt(i)
		}
		f, _ := x.Float64()
		return starlark.Float(f)
	case float64:
		if x == float64(int64(x)) {
			return starlark.MakeInt64(int64(x))
		}
		return starlark.Float(x)
	case string:
		return starlark.String(x)
	case []any:
		l := make([]starlark.Value, len(x))
		for i, e := range x {
			l[i] = toStar(e)
		}
		return starlark.NewList(l)
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		d := starlark.NewDict(len(x))
		for _, k := range keys {
			_ = d.SetKey(starlark.String(k), toStar(x[k]))
		}
		return d
	}
	return starlark.String(fmt.Sprint(v))
}

// maxDepth bounds toJSON's recursion; a cycle is refused by name before it.
const maxDepth = 100

// toJSON converts a Starlark value to JSON-shaped Go values. A cyclic or
// too deeply nested value is an error: an unguarded recursion would be a Go
// stack overflow, which kills the whole sidecar.
func toJSON(v starlark.Value) (any, error) {
	return (&encoder{seen: map[starlark.Value]bool{}}).enc(v, 0)
}

type encoder struct{ seen map[starlark.Value]bool } // containers on the current path

func (e *encoder) enc(v starlark.Value, depth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("value nested deeper than %d", maxDepth)
	}
	switch x := v.(type) {
	case starlark.NoneType:
		return nil, nil
	case starlark.Bool:
		return bool(x), nil
	case starlark.Int:
		if i, ok := x.Int64(); ok {
			return i, nil
		}
		return x.String(), nil
	case starlark.Float:
		return float64(x), nil
	case starlark.String:
		return string(x), nil
	case *starlark.List, *starlark.Dict:
		if e.seen[v] {
			return nil, errors.New("cyclic value cannot be encoded")
		}
		e.seen[v] = true
		defer delete(e.seen, v)
		if l, ok := x.(*starlark.List); ok {
			out := make([]any, l.Len())
			for i := range out {
				var err error
				if out[i], err = e.enc(l.Index(i), depth+1); err != nil {
					return nil, err
				}
			}
			return out, nil
		}
		m := map[string]any{}
		for _, kv := range x.(*starlark.Dict).Items() {
			k, ok := starlark.AsString(kv[0])
			if !ok {
				k = kv[0].String()
			}
			var err error
			if m[k], err = e.enc(kv[1], depth+1); err != nil {
				return nil, err
			}
		}
		return m, nil
	case starlark.Tuple:
		out := make([]any, len(x))
		for i, el := range x {
			var err error
			if out[i], err = e.enc(el, depth+1); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return v.String(), nil
}

func jsonEncode(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, _ []starlark.Tuple) (starlark.Value, error) {
	if len(args) != 1 {
		return nil, errors.New("json_encode takes one value")
	}
	jv, err := toJSON(args[0])
	if err != nil {
		return nil, fmt.Errorf("json_encode: %w", err)
	}
	b, _ := json.Marshal(jv)
	return starlark.String(b), nil
}
