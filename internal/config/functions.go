package config

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"dario.cat/mergo"
	"github.com/bmatcuk/doublestar/v4"
	"github.com/hashicorp/hcl/v2/ext/tryfunc"
	"github.com/pyrxm/jordplate/internal/fsguard"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
	ctyyaml "github.com/zclconf/go-cty-yaml"
)

func stdFunctions(opts Options) map[string]function.Function {
	return map[string]function.Function{
		"env":        envFunc,
		"file":       fileFunc(opts.FS),
		"tryfile":    tryFileFunc(opts.FS),
		"exec":       execFunc(opts.AllowExec, opts.FS.Dir()),
		"try":        tryfunc.TryFunc,
		"can":        tryfunc.CanFunc,
		"upper":      stdlib.UpperFunc,
		"lower":      stdlib.LowerFunc,
		"trim":       stdlib.TrimSpaceFunc,
		"split":      stdlib.SplitFunc,
		"join":       stdlib.JoinFunc,
		"replace":    stdlib.ReplaceFunc,
		"jsonencode": stdlib.JSONEncodeFunc,
		"jsondecode": stdlib.JSONDecodeFunc,
		"yamlencode": ctyyaml.YAMLEncodeFunc,
		"yamldecode": ctyyaml.YAMLDecodeFunc,
		"format":     stdlib.FormatFunc,
		"concat":     stdlib.ConcatFunc,
		"length":     lengthFunc,
		"keys":       stdlib.KeysFunc,
		"values":     stdlib.ValuesFunc,
		"merge":      stdlib.MergeFunc,
		"deep_merge": deepMergeFunc,
		"contains":   stdlib.ContainsFunc,

		"trimprefix":   stdlib.TrimPrefixFunc,
		"trimsuffix":   stdlib.TrimSuffixFunc,
		"compact":      stdlib.CompactFunc,
		"distinct":     stdlib.DistinctFunc,
		"coalesce":     coalesceFunc,
		"coalescelist": stdlib.CoalesceListFunc,

		"startswith": startsWithFunc,
		"endswith":   endsWithFunc,
		"fileset":    filesetFunc(opts.FS),

		"element":   stdlib.ElementFunc,
		"flatten":   stdlib.FlattenFunc,
		"index":     indexFunc,
		"lookup":    stdlib.LookupFunc,
		"range":     stdlib.RangeFunc,
		"sort":      stdlib.SortFunc,
		"zipmap":    stdlib.ZipmapFunc,
		"alltrue":   alltrueFunc,
		"anytrue":   anytrueFunc,
		"transpose": transposeFunc,

		"abspath":    abspathFunc,
		"dirname":    dirnameFunc,
		"basename":   basenameFunc,
		"pathexpand": pathexpandFunc,
		"fileexists": fileexistsFunc(opts.FS),

		"base64encode": base64EncodeFunc,
		"base64decode": base64DecodeFunc,
		"urlencode":    urlencodeFunc,
		"md5":          md5Func,
		"sha1":         sha1Func,
		"sha256":       sha256Func,
		"sha512":       sha512Func,

		"url_get": urlGetFunc(opts.AllowNet),
		"decrypt": decryptFunc(opts.AgeIdentities, opts.DryRun),
		"type":    typeFunc,

		"get_platform": getPlatformFunc,
	}
}

// deep_merge(opts?, maps...) -> object. Deeply merges objects/maps; later
// values win. The first argument is optionally an object whose keys are all
// option names below with bool values — if so, it is interpreted as flags
// rather than as a map to merge. Putting opts first lets callers expand a list of maps with
// HCL's ... operator without conflicting with the opts argument.
//
//	append_slices     - concatenate slices instead of replacing.
//	merge_slice_items - merge slice elements pairwise by index.
//
// Backed by dario.cat/mergo. Non-object/map arguments are an error.
var deepMergeFunc = function.New(&function.Spec{
	Params: []function.Parameter{},
	VarParam: &function.Parameter{
		Name:             "values",
		Type:             cty.DynamicPseudoType,
		AllowDynamicType: true,
		AllowNull:        true,
	},
	Type: func(args []cty.Value) (cty.Type, error) {
		return cty.DynamicPseudoType, nil
	},
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		maps, opts := args, deepMergeOpts{}
		if len(args) > 0 {
			if o, ok := parseDeepMergeOpts(args[0]); ok {
				maps, opts = args[1:], o
			}
		}
		if len(maps) == 0 {
			return cty.EmptyObjectVal, nil
		}

		mergoOpts := []func(*mergo.Config){mergo.WithOverride}
		if opts.appendSlices {
			mergoOpts = append(mergoOpts, mergo.WithAppendSlice)
		}
		if opts.mergeSliceItems {
			mergoOpts = append(mergoOpts, mergo.WithSliceDeepCopy)
		}

		dst := map[string]any{}
		for i, m := range maps {
			src, ok := ToGo(m).(map[string]any)
			if !ok {
				return cty.NilVal, fmt.Errorf("deep_merge: argument %d is not an object/map", i+1)
			}
			if err := mergo.Merge(&dst, src, mergoOpts...); err != nil {
				return cty.NilVal, fmt.Errorf("deep_merge: %w", err)
			}
		}
		return FromGo(dst), nil
	},
})

type deepMergeOpts struct {
	appendSlices    bool
	mergeSliceItems bool
}

// parseDeepMergeOpts reports whether v is a deep_merge options object: a
// non-null object/map whose keys are all option names with bool values.
// Empty {} counts as "no options"; merging {} is a no-op anyway.
func parseDeepMergeOpts(v cty.Value) (o deepMergeOpts, ok bool) {
	if v.IsNull() || !(v.Type().IsObjectType() || v.Type().IsMapType()) {
		return o, false
	}
	for it := v.ElementIterator(); it.Next(); {
		k, val := it.Element()
		if val.IsNull() || val.Type() != cty.Bool {
			return o, false
		}
		switch k.AsString() {
		case "append_slices":
			o.appendSlices = val.True()
		case "merge_slice_items":
			o.mergeSliceItems = val.True()
		default:
			return o, false
		}
	}
	return o, true
}

// coalesce(args...) -> first arg that is neither null nor an empty string
// (matching Terraform semantics; cty's CoalesceFunc treats "" as a valid value).
var coalesceFunc = function.New(&function.Spec{
	Params: []function.Parameter{},
	VarParam: &function.Parameter{
		Name:             "vals",
		Type:             cty.DynamicPseudoType,
		AllowDynamicType: true,
		AllowNull:        true,
	},
	Type: function.StaticReturnType(cty.DynamicPseudoType),
	Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
		for _, a := range args {
			if a.IsNull() {
				continue
			}
			if a.Type() == cty.String && a.AsString() == "" {
				continue
			}
			return a, nil
		}
		return cty.NilVal, fmt.Errorf("no non-null, non-empty arguments")
	},
})

// length(value) -> number. Unlike cty's LengthFunc it also accepts strings
// (counted in characters) and objects, which is what HCL `{ ... }` maps are.
var lengthFunc = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "value", Type: cty.DynamicPseudoType, AllowDynamicType: true}},
	Type:   function.StaticReturnType(cty.Number),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		v := args[0]
		if v.Type() == cty.String {
			return stdlib.Strlen(v)
		}
		if !v.CanIterateElements() {
			return cty.NilVal, fmt.Errorf("length: argument must be a string, list, map, set, tuple or object, got %s", v.Type().FriendlyName())
		}
		return cty.NumberIntVal(int64(v.LengthInt())), nil
	},
})

// startswith(str, prefix) -> bool
var startsWithFunc = function.New(&function.Spec{
	Params: []function.Parameter{
		{Name: "str", Type: cty.String},
		{Name: "prefix", Type: cty.String},
	},
	Type: function.StaticReturnType(cty.Bool),
	Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
		return cty.BoolVal(strings.HasPrefix(args[0].AsString(), args[1].AsString())), nil
	},
})

// endswith(str, suffix) -> bool
var endsWithFunc = function.New(&function.Spec{
	Params: []function.Parameter{
		{Name: "str", Type: cty.String},
		{Name: "suffix", Type: cty.String},
	},
	Type: function.StaticReturnType(cty.Bool),
	Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
		return cty.BoolVal(strings.HasSuffix(args[0].AsString(), args[1].AsString())), nil
	},
})

// fileset(path, pattern) -> sorted list of file paths (relative to path) matching
// pattern. Patterns support `*`, `?`, character classes, and `**` recursive globs.
// path must be inside the config directory unless --allow-any-path is set.
func filesetFunc(g *fsguard.Guard) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{
			{Name: "path", Type: cty.String},
			{Name: "pattern", Type: cty.String},
		},
		Type: function.StaticReturnType(cty.Set(cty.String)),
		Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
			root := args[0].AsString()
			pattern := args[1].AsString()
			if !doublestar.ValidatePattern(pattern) {
				return cty.NilVal, fmt.Errorf("invalid fileset pattern %q", pattern)
			}
			abs, err := filepath.Abs(root)
			if err != nil {
				return cty.NilVal, err
			}
			fsys, err := g.FS(abs)
			if err != nil {
				return cty.NilVal, fmt.Errorf("fileset(%q, %q): %w", root, pattern, explainRelative(g, root, err))
			}
			// Following symlinked directories lists every file again under
			// each link (current -> . gives current/current/...), so don't.
			matches, err := doublestar.Glob(fsys, pattern, doublestar.WithFilesOnly(), doublestar.WithNoFollow())
			if err != nil {
				return cty.NilVal, fmt.Errorf("fileset(%q, %q): %w", root, pattern, err)
			}
			vals := make([]cty.Value, 0, len(matches))
			for _, m := range matches {
				// WithNoFollow returns symlinks to directories as matches; drop them.
				if fi, err := fs.Stat(fsys, m); err == nil && fi.IsDir() {
					continue
				}
				vals = append(vals, cty.StringVal(filepath.ToSlash(m)))
			}
			if len(vals) == 0 {
				return cty.SetValEmpty(cty.String), nil
			}
			return cty.SetVal(vals), nil
		},
	})
}

// env(name)           -> string, "" if unset
// env(name, default)  -> string, default if unset
var envFunc = function.New(&function.Spec{
	Params: []function.Parameter{
		{Name: "name", Type: cty.String},
	},
	VarParam: &function.Parameter{Name: "default", Type: cty.String},
	Type:     function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
		name := args[0].AsString()
		if v, ok := os.LookupEnv(name); ok {
			return cty.StringVal(v), nil
		}
		if len(args) > 1 {
			return args[1], nil
		}
		return cty.StringVal(""), nil
	},
})

// Relative paths given to the file functions (file, tryfile, fileexists,
// fileset) resolve against the process working directory, as they always
// have; the guard then rejects anything outside the config directory unless
// --allow-any-path is set.
func readGuarded(g *fsguard.Guard, p string) ([]byte, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return nil, err
	}
	b, err := g.ReadFile(abs)
	return b, explainRelative(g, p, err)
}

// explainRelative adds context when a relative path lands outside the config
// directory only because jordplate was run from somewhere else. In that case
// the right fix is to change directory, not to pass --allow-any-path.
func explainRelative(g *fsguard.Guard, p string, err error) error {
	var oe *fsguard.OutsideError
	if err == nil || filepath.IsAbs(p) || !errors.As(err, &oe) {
		return err
	}
	wd, werr := os.Getwd()
	if werr != nil || g.Check(wd) == nil {
		return err
	}
	return fmt.Errorf("relative paths in file functions resolve against the working directory (%s); run from %s instead: %w", wd, g.Dir(), err)
}

// file(path) -> string contents, errors if missing
func fileFunc(g *fsguard.Guard) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "path", Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
			b, err := readGuarded(g, args[0].AsString())
			if err != nil {
				return cty.NilVal, err
			}
			return cty.StringVal(string(b)), nil
		},
	})
}

// tryfile(path, default) -> string contents, default if missing. A path
// outside the config directory is an error, not a miss.
func tryFileFunc(g *fsguard.Guard) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{
			{Name: "path", Type: cty.String},
			{Name: "default", Type: cty.String},
		},
		Type: function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
			b, err := readGuarded(g, args[0].AsString())
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return args[1], nil
				}
				return cty.NilVal, err
			}
			return cty.StringVal(string(b)), nil
		},
	})
}

// exec(cmd, args...) -> trimmed stdout. Disabled unless --allow-exec is set.
// Runs in dir (the config directory), like hooks, so a relative command such
// as ./scripts/version.sh works wherever jordplate is run from.
func execFunc(allow bool, dir string) function.Function {
	return function.New(&function.Spec{
		Params:   []function.Parameter{{Name: "command", Type: cty.String}},
		VarParam: &function.Parameter{Name: "args", Type: cty.String},
		Type:     function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, retType cty.Type) (cty.Value, error) {
			if !allow {
				return cty.NilVal, fmt.Errorf("exec() is disabled; pass --allow-exec to enable external command execution")
			}
			cmdName := args[0].AsString()
			cmdArgs := make([]string, 0, len(args)-1)
			for _, a := range args[1:] {
				cmdArgs = append(cmdArgs, a.AsString())
			}
			c := exec.Command(cmdName, cmdArgs...)
			c.Dir = dir
			out, err := c.Output()
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					return cty.NilVal, fmt.Errorf("exec(%s) failed: %w: %s", cmdName, err, string(ee.Stderr))
				}
				return cty.NilVal, fmt.Errorf("exec(%s) failed: %w", cmdName, err)
			}
			return cty.StringVal(strings.TrimRight(string(out), "\r\n")), nil
		},
	})
}

// -----------------------------------------------------------------------------
// Collection helpers: alltrue, anytrue, transpose
// -----------------------------------------------------------------------------

// isTruthyElement returns true for cty.True and the string "true".
// Anything else (false, numbers, other strings, null) is considered not-true.
func isTruthyElement(v cty.Value) bool {
	if v.IsNull() {
		return false
	}
	if v.RawEquals(cty.True) {
		return true
	}
	if v.Type() == cty.String && v.AsString() == "true" {
		return true
	}
	return false
}

// index(list, value) -> number. Returns the first index where value is found,
// errors if absent. Matches Terraform semantics; cty.IndexFunc indexes by
// number instead, so we provide our own.
var indexFunc = function.New(&function.Spec{
	Params: []function.Parameter{
		{Name: "list", Type: cty.DynamicPseudoType, AllowDynamicType: true},
		{Name: "value", Type: cty.DynamicPseudoType, AllowDynamicType: true, AllowNull: true},
	},
	Type: function.StaticReturnType(cty.Number),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		list := args[0]
		target := args[1]
		// Maps, objects and sets have no positions, only sorted keys.
		if ty := list.Type(); !ty.IsListType() && !ty.IsTupleType() {
			return cty.NilVal, fmt.Errorf("index: first argument must be a list or tuple, got %s", ty.FriendlyName())
		}
		i := 0
		for it := list.ElementIterator(); it.Next(); {
			_, v := it.Element()
			if v.RawEquals(target) {
				return cty.NumberIntVal(int64(i)), nil
			}
			i++
		}
		return cty.NilVal, fmt.Errorf("index: value not found in list")
	},
})

// alltrue(list) -> bool. Returns true if every element is truthy. Empty -> true.
var alltrueFunc = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "list", Type: cty.DynamicPseudoType, AllowDynamicType: true}},
	Type:   function.StaticReturnType(cty.Bool),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		v := args[0]
		if !v.CanIterateElements() {
			return cty.NilVal, fmt.Errorf("alltrue: argument must be a list, set, or tuple")
		}
		for it := v.ElementIterator(); it.Next(); {
			_, e := it.Element()
			if !isTruthyElement(e) {
				return cty.False, nil
			}
		}
		return cty.True, nil
	},
})

// anytrue(list) -> bool. Returns true if any element is truthy. Empty -> false.
var anytrueFunc = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "list", Type: cty.DynamicPseudoType, AllowDynamicType: true}},
	Type:   function.StaticReturnType(cty.Bool),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		v := args[0]
		if !v.CanIterateElements() {
			return cty.NilVal, fmt.Errorf("anytrue: argument must be a list, set, or tuple")
		}
		for it := v.ElementIterator(); it.Next(); {
			_, e := it.Element()
			if isTruthyElement(e) {
				return cty.True, nil
			}
		}
		return cty.False, nil
	},
})

// transpose(map) -> map. Swaps keys and values in a map of string lists.
// Element lists in the result are sorted for deterministic output.
var transposeFunc = function.New(&function.Spec{
	Params: []function.Parameter{
		{Name: "values", Type: cty.Map(cty.List(cty.String))},
	},
	Type: function.StaticReturnType(cty.Map(cty.List(cty.String))),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		// cty rejects a null map before Impl runs, but not nulls nested inside it.
		in := args[0]
		out := map[string][]string{}
		for it := in.ElementIterator(); it.Next(); {
			k, list := it.Element()
			key := k.AsString()
			if list.IsNull() {
				return cty.NilVal, fmt.Errorf("transpose: list for key %q is null", key)
			}
			for it2 := list.ElementIterator(); it2.Next(); {
				_, v := it2.Element()
				if v.IsNull() {
					return cty.NilVal, fmt.Errorf("transpose: list for key %q contains null", key)
				}
				out[v.AsString()] = append(out[v.AsString()], key)
			}
		}
		if len(out) == 0 {
			return cty.MapValEmpty(cty.List(cty.String)), nil
		}
		result := make(map[string]cty.Value, len(out))
		for k, lst := range out {
			sort.Strings(lst)
			vals := make([]cty.Value, len(lst))
			for i, s := range lst {
				vals[i] = cty.StringVal(s)
			}
			result[k] = cty.ListVal(vals)
		}
		return cty.MapVal(result), nil
	},
})

// -----------------------------------------------------------------------------
// Filesystem helpers: abspath, dirname, basename, pathexpand, fileexists
// -----------------------------------------------------------------------------

func stringPathFunc(impl func(string) (string, error)) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "path", Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			out, err := impl(args[0].AsString())
			if err != nil {
				return cty.NilVal, err
			}
			return cty.StringVal(out), nil
		},
	})
}

var abspathFunc = stringPathFunc(filepath.Abs)
var dirnameFunc = stringPathFunc(func(p string) (string, error) { return filepath.Dir(p), nil })
var basenameFunc = stringPathFunc(func(p string) (string, error) { return filepath.Base(p), nil })

// pathexpand expands a leading "~" or "~/" to the user's home directory.
var pathexpandFunc = stringPathFunc(func(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
})

// fileexists(path) -> bool. True for regular files, false if missing,
// errors if the path exists but is a directory or is outside the config
// directory.
func fileexistsFunc(g *fsguard.Guard) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "path", Type: cty.String}},
		Type:   function.StaticReturnType(cty.Bool),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			p := args[0].AsString()
			abs, err := filepath.Abs(p)
			if err != nil {
				return cty.NilVal, err
			}
			info, err := g.Stat(abs)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return cty.False, nil
				}
				return cty.NilVal, explainRelative(g, p, err)
			}
			if info.IsDir() {
				return cty.NilVal, fmt.Errorf("fileexists: %s is a directory, not a file", p)
			}
			return cty.True, nil
		},
	})
}

// -----------------------------------------------------------------------------
// Encoding & hashing: base64encode/decode, urlencode, md5, sha1, sha256, sha512
// -----------------------------------------------------------------------------

var base64EncodeFunc = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "s", Type: cty.String}},
	Type:   function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		return cty.StringVal(base64.StdEncoding.EncodeToString([]byte(args[0].AsString()))), nil
	},
})

var base64DecodeFunc = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "s", Type: cty.String}},
	Type:   function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		b, err := base64.StdEncoding.DecodeString(args[0].AsString())
		if err != nil {
			return cty.NilVal, fmt.Errorf("base64decode: %w", err)
		}
		return cty.StringVal(string(b)), nil
	},
})

var urlencodeFunc = function.New(&function.Spec{
	Params: []function.Parameter{{Name: "s", Type: cty.String}},
	Type:   function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		return cty.StringVal(url.QueryEscape(args[0].AsString())), nil
	},
})

func hashHexFunc(hasher func() hash.Hash) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "data", Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			h := hasher()
			h.Write([]byte(args[0].AsString()))
			return cty.StringVal(hex.EncodeToString(h.Sum(nil))), nil
		},
	})
}

var (
	md5Func    = hashHexFunc(md5.New)
	sha1Func   = hashHexFunc(sha1.New)
	sha256Func = hashHexFunc(sha256.New)
	sha512Func = hashHexFunc(sha512.New)
)

// -----------------------------------------------------------------------------
// Network: url_get
// -----------------------------------------------------------------------------

// url_get(url) -> string body. Performs an HTTP GET with a 10s timeout and
// caps the response body at 10 MiB. Disabled unless --allow-net is set. The
// check lives in Impl so try()/can() cannot bypass it: they only swallow the
// error, and no request is made.
func urlGetFunc(allow bool) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "url", Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			if !allow {
				return cty.NilVal, fmt.Errorf("url_get() is disabled; pass --allow-net to enable network access")
			}
			client := &http.Client{Timeout: 10 * time.Second}
			resp, err := client.Get(args[0].AsString())
			if err != nil {
				return cty.NilVal, fmt.Errorf("url_get: %w", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode >= 400 {
				return cty.NilVal, fmt.Errorf("url_get: HTTP %d", resp.StatusCode)
			}
			const limit = 10 << 20
			// Read one byte past the limit so an oversized body is an error,
			// not silently cut (a cut YAML or JSON file often still parses).
			body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
			if err != nil {
				return cty.NilVal, fmt.Errorf("url_get: read body: %w", err)
			}
			if len(body) > limit {
				return cty.NilVal, fmt.Errorf("url_get: response body is larger than 10 MiB")
			}
			return cty.StringVal(string(body)), nil
		},
	})
}

// -----------------------------------------------------------------------------
// Misc: type
// -----------------------------------------------------------------------------

// type(value) -> string. Returns the cty friendly-name of the value's type
// ("string", "number", "list of string", etc.).
var typeFunc = function.New(&function.Spec{
	Params: []function.Parameter{
		{Name: "value", Type: cty.DynamicPseudoType, AllowDynamicType: true, AllowNull: true},
	},
	Type: function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		return cty.StringVal(args[0].Type().FriendlyName()), nil
	},
})

// get_platform() -> string. Returns the host operating system as reported by
// the Go runtime: "linux", "darwin", "windows", "freebsd", etc.
var getPlatformFunc = function.New(&function.Spec{
	Params: []function.Parameter{},
	Type:   function.StaticReturnType(cty.String),
	Impl: func(_ []cty.Value, _ cty.Type) (cty.Value, error) {
		return cty.StringVal(runtime.GOOS), nil
	},
})
