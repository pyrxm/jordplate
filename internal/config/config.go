package config

import (
	"fmt"
	"path/filepath"
	"sort"

	"filippo.io/age"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/pyrxm/jordplate/internal/fsguard"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
)

// Options control optional behaviour during HCL evaluation.
type Options struct {
	// AllowExec enables the exec() HCL function. When false, exec() returns an
	// error so untrusted configs cannot run external commands.
	AllowExec bool

	// AllowNet enables the url_get() HCL function. When false, url_get()
	// returns an error so untrusted configs cannot make network requests
	// (e.g. to exfiltrate secrets or reach cloud metadata endpoints).
	AllowNet bool

	// FS mediates file(), tryfile(), fileexists() and fileset(). When nil,
	// Load confines them to the directory containing the config file.
	FS *fsguard.Guard

	// AgeIdentities are the identities decrypt() tries; nil makes decrypt()
	// fail outside dry-run.
	AgeIdentities []age.Identity

	// DryRun makes decrypt() return a placeholder instead of decrypting.
	DryRun bool
}

// Config is the fully-evaluated jordplate configuration.
type Config struct {
	Locals    map[string]cty.Value
	Templates []Template
	PreHooks  []Hook
	PostHooks []Hook
}

// Template describes one render target declared by a `template "name" {}` block.
type Template struct {
	Name        string
	Source      string
	Destination string
	Values      cty.Value
	Enabled     bool
}

// Hook describes a pre_hook or post_hook block. Hooks are returned in
// dependency-resolved order: any hook listed in DependsOn appears earlier in
// the slice.
type Hook struct {
	Name      string
	Command   []string
	DependsOn []string
}

var fileSchema = &hcl.BodySchema{
	Blocks: []hcl.BlockHeaderSchema{
		{Type: "locals"},
		{Type: "template", LabelNames: []string{"name"}},
		{Type: "pre_hook", LabelNames: []string{"name"}},
		{Type: "post_hook", LabelNames: []string{"name"}},
	},
}

var templateSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "source", Required: true},
		{Name: "destination", Required: true},
		{Name: "values"},
		{Name: "count"},
		{Name: "for_each"},
		{Name: "enabled"},
	},
}

var hookSchema = &hcl.BodySchema{
	Attributes: []hcl.AttributeSchema{
		{Name: "command", Required: true},
		{Name: "depends_on"},
	},
}

// Load parses and evaluates the HCL config file at path.
func Load(path string, opts Options) (*Config, error) {
	parser := hclparse.NewParser()
	file, diags := parser.ParseHCLFile(path)
	if diags.HasErrors() {
		return nil, diags
	}

	content, diags := file.Body.Content(fileSchema)
	if diags.HasErrors() {
		return nil, diags
	}

	if opts.FS == nil {
		g, err := fsguard.Open(filepath.Dir(path), false)
		if err != nil {
			return nil, err
		}
		defer g.Close()
		opts.FS = g
	}
	funcs := stdFunctions(opts)

	locals, err := evaluateLocals(content.Blocks.OfType("locals"), funcs)
	if err != nil {
		return nil, err
	}

	evalCtx := &hcl.EvalContext{
		Functions: funcs,
		Variables: map[string]cty.Value{
			"local": objectOrEmpty(locals),
		},
	}

	templates, err := evaluateTemplates(content.Blocks.OfType("template"), evalCtx)
	if err != nil {
		return nil, err
	}

	preHooks, err := evaluateHooks("pre_hook", content.Blocks.OfType("pre_hook"), evalCtx)
	if err != nil {
		return nil, err
	}
	postHooks, err := evaluateHooks("post_hook", content.Blocks.OfType("post_hook"), evalCtx)
	if err != nil {
		return nil, err
	}

	return &Config{
		Locals:    locals,
		Templates: templates,
		PreHooks:  preHooks,
		PostHooks: postHooks,
	}, nil
}

func evaluateLocals(blocks hcl.Blocks, funcs map[string]function.Function) (map[string]cty.Value, error) {
	resolved := map[string]cty.Value{}
	type pendingAttr struct {
		attr *hcl.Attribute
		deps []string
	}
	pending := map[string]pendingAttr{}

	type rawAttr struct {
		attr *hcl.Attribute
		raw  []string
	}
	raw := map[string]rawAttr{}
	for _, block := range blocks {
		attrs, diags := block.Body.JustAttributes()
		if diags.HasErrors() {
			return nil, diags
		}
		for name, attr := range attrs {
			if _, exists := raw[name]; exists {
				return nil, fmt.Errorf("local %q declared more than once", name)
			}
			deps, err := localDeps(attr.Expr.Variables())
			if err != nil {
				return nil, fmt.Errorf("local %q: %w", name, err)
			}
			raw[name] = rawAttr{attr: attr, raw: deps}
		}
	}
	// Filter deps to only locals that are actually declared. References to
	// undeclared locals (e.g. inside try()/can()) are left to evaluation, where
	// the function decides whether to swallow the error.
	for name, r := range raw {
		filtered := r.raw[:0]
		for _, d := range r.raw {
			if _, ok := raw[d]; ok {
				filtered = append(filtered, d)
			}
		}
		pending[name] = pendingAttr{attr: r.attr, deps: filtered}
	}

	// Walk locals in declaration order, not map order, so exec() side effects
	// and the first error reported are the same on every run.
	order := make([]string, 0, len(pending))
	for name := range pending {
		order = append(order, name)
	}
	sort.Slice(order, func(i, j int) bool {
		return pending[order[i]].attr.Range.Start.Byte < pending[order[j]].attr.Range.Start.Byte
	})

	for len(pending) > 0 {
		progress := false
		for _, name := range order {
			p, ok := pending[name]
			if !ok || !depsResolved(p.deps, resolved) {
				continue
			}
			evalCtx := &hcl.EvalContext{
				Functions: funcs,
				Variables: map[string]cty.Value{
					"local": objectOrEmpty(resolved),
				},
			}
			val, diags := p.attr.Expr.Value(evalCtx)
			if diags.HasErrors() {
				return nil, diags
			}
			resolved[name] = val
			delete(pending, name)
			progress = true
		}
		if !progress {
			names := make([]string, 0, len(pending))
			for n := range pending {
				names = append(names, n)
			}
			sort.Strings(names)
			return nil, fmt.Errorf("locals form a cycle or reference unknown locals: %v", names)
		}
	}
	return resolved, nil
}

func evaluateTemplates(blocks hcl.Blocks, evalCtx *hcl.EvalContext) ([]Template, error) {
	var templates []Template
	for _, block := range blocks {
		content, diags := block.Body.Content(templateSchema)
		if diags.HasErrors() {
			return nil, diags
		}

		iters, err := planIterations(block.Labels[0], content.Attributes, evalCtx)
		if err != nil {
			return nil, err
		}

		for _, iter := range iters {
			// enabled comes first and a disabled instance stops there, so its
			// other attributes may use data only enabled instances have, and
			// their function calls (exec, url_get, file) do not run.
			t := Template{Name: iter.name, Enabled: true, Values: cty.EmptyObjectVal}
			if attr, ok := content.Attributes["enabled"]; ok {
				val, diags := attr.Expr.Value(iter.ctx)
				if diags.HasErrors() {
					return nil, diags
				}
				if val.IsNull() || val.Type() != cty.Bool {
					return nil, fmt.Errorf("template '%s': enabled must be a boolean", iter.name)
				}
				t.Enabled = val.True()
			}
			if !t.Enabled {
				templates = append(templates, t)
				continue
			}
			if err := evalString(content.Attributes["source"], iter.ctx, &t.Source); err != nil {
				return nil, fmt.Errorf("template %q: %w", iter.name, err)
			}
			if err := evalString(content.Attributes["destination"], iter.ctx, &t.Destination); err != nil {
				return nil, fmt.Errorf("template %q: %w", iter.name, err)
			}
			if attr, ok := content.Attributes["values"]; ok {
				val, diags := attr.Expr.Value(iter.ctx)
				if diags.HasErrors() {
					return nil, diags
				}
				// Its keys become the template's variables.
				if !val.IsNull() && !val.Type().IsObjectType() && !val.Type().IsMapType() {
					return nil, fmt.Errorf("template %q: values must be an object, got %s", iter.name, val.Type().FriendlyName())
				}
				t.Values = val
			}
			templates = append(templates, t)
		}
	}
	return templates, nil
}

// evaluateHooks parses pre_hook / post_hook blocks and returns them ordered
// such that every hook appears after the hooks it depends on. The kind argument
// is "pre_hook" or "post_hook" and is only used to make error messages clearer.
func evaluateHooks(kind string, blocks hcl.Blocks, evalCtx *hcl.EvalContext) ([]Hook, error) {
	if len(blocks) == 0 {
		return nil, nil
	}

	hooks := make(map[string]Hook, len(blocks))
	order := make([]string, 0, len(blocks))

	for _, block := range blocks {
		name := block.Labels[0]
		if _, exists := hooks[name]; exists {
			return nil, fmt.Errorf("%s %q declared more than once", kind, name)
		}

		content, diags := block.Body.Content(hookSchema)
		if diags.HasErrors() {
			return nil, diags
		}

		cmdAttr := content.Attributes["command"]
		cmdVal, diags := cmdAttr.Expr.Value(evalCtx)
		if diags.HasErrors() {
			return nil, diags
		}
		cmd, err := stringList(cmdVal)
		if err != nil {
			return nil, fmt.Errorf("%s %q: command %w", kind, name, err)
		}
		if len(cmd) == 0 {
			return nil, fmt.Errorf("%s %q: command must contain at least one element", kind, name)
		}

		var deps []string
		if attr, ok := content.Attributes["depends_on"]; ok {
			depVal, diags := attr.Expr.Value(evalCtx)
			if diags.HasErrors() {
				return nil, diags
			}
			deps, err = stringList(depVal)
			if err != nil {
				return nil, fmt.Errorf("%s %q: depends_on %w", kind, name, err)
			}
			for _, d := range deps {
				if d == name {
					return nil, fmt.Errorf("%s %q depends on itself", kind, name)
				}
			}
		}

		hooks[name] = Hook{Name: name, Command: cmd, DependsOn: deps}
		order = append(order, name)
	}

	for _, h := range hooks {
		for _, d := range h.DependsOn {
			if _, ok := hooks[d]; !ok {
				return nil, fmt.Errorf("%s %q depends on unknown %s %q", kind, h.Name, kind, d)
			}
		}
	}

	resolved := map[string]bool{}
	out := make([]Hook, 0, len(hooks))
	remaining := append([]string(nil), order...)
	for len(remaining) > 0 {
		progress := false
		next := remaining[:0]
		for _, name := range remaining {
			h := hooks[name]
			ready := true
			for _, d := range h.DependsOn {
				if !resolved[d] {
					ready = false
					break
				}
			}
			if !ready {
				next = append(next, name)
				continue
			}
			out = append(out, h)
			resolved[name] = true
			progress = true
		}
		remaining = next
		if !progress {
			sort.Strings(remaining)
			return nil, fmt.Errorf("%ss form a dependency cycle: %v", kind, remaining)
		}
	}
	return out, nil
}

// stringList converts a cty list/tuple/set of strings into a Go slice. It
// returns a verb-friendly error message that callers prefix with the attribute
// name, e.g. "command must be a list of strings".
func stringList(v cty.Value) ([]string, error) {
	if v.IsNull() {
		return nil, fmt.Errorf("must not be null")
	}
	ty := v.Type()
	if !(ty.IsListType() || ty.IsTupleType() || ty.IsSetType()) {
		return nil, fmt.Errorf("must be a list of strings, got %s", ty.FriendlyName())
	}
	out := make([]string, 0, v.LengthInt())
	for it := v.ElementIterator(); it.Next(); {
		_, e := it.Element()
		if e.IsNull() || e.Type() != cty.String {
			return nil, fmt.Errorf("must be a list of strings")
		}
		out = append(out, e.AsString())
	}
	return out, nil
}

type iteration struct {
	name string
	ctx  *hcl.EvalContext
}

// planIterations expands a template block into one iteration per count/for_each
// element. When neither is present, a single iteration is returned that uses
// baseCtx unchanged.
func planIterations(label string, attrs hcl.Attributes, baseCtx *hcl.EvalContext) ([]iteration, error) {
	countAttr := attrs["count"]
	forEachAttr := attrs["for_each"]

	if countAttr != nil && forEachAttr != nil {
		return nil, fmt.Errorf("template %q: count and for_each are mutually exclusive", label)
	}

	if countAttr == nil && forEachAttr == nil {
		return []iteration{{name: label, ctx: baseCtx}}, nil
	}

	if countAttr != nil {
		val, diags := countAttr.Expr.Value(baseCtx)
		if diags.HasErrors() {
			return nil, diags
		}
		if val.IsNull() || val.Type() != cty.Number {
			return nil, fmt.Errorf("template %q: count must be a number", label)
		}
		bf := val.AsBigFloat()
		if !bf.IsInt() {
			return nil, fmt.Errorf("template %q: count must be a whole number", label)
		}
		n, _ := bf.Int64()
		if n < 0 {
			return nil, fmt.Errorf("template %q: count must be >= 0", label)
		}
		// A typo like 1e30 must be an error, not a crash or an out-of-memory.
		const maxCount = 10000
		if n > maxCount {
			return nil, fmt.Errorf("template %q: count must be at most %d", label, maxCount)
		}
		iters := make([]iteration, 0, n)
		for i := int64(0); i < n; i++ {
			child := baseCtx.NewChild()
			child.Variables = map[string]cty.Value{
				"count": cty.ObjectVal(map[string]cty.Value{
					"index": cty.NumberIntVal(i),
				}),
			}
			iters = append(iters, iteration{
				name: fmt.Sprintf("%s[%d]", label, i),
				ctx:  child,
			})
		}
		return iters, nil
	}

	val, diags := forEachAttr.Expr.Value(baseCtx)
	if diags.HasErrors() {
		return nil, diags
	}
	if val.IsNull() {
		return nil, fmt.Errorf("template %q: for_each must not be null", label)
	}
	ty := val.Type()

	switch {
	case ty.IsSetType() && !ty.ElementType().Equals(cty.String):
		return nil, fmt.Errorf("template %q: for_each set must contain only strings, got set of %s", label, ty.ElementType().FriendlyName())

	case ty.IsMapType() || ty.IsObjectType() || ty.IsSetType():
		// A set's iterator yields each element as both key and value.
		type kv struct {
			k string
			v cty.Value
		}
		pairs := make([]kv, 0, val.LengthInt())
		for it := val.ElementIterator(); it.Next(); {
			k, v := it.Element()
			pairs = append(pairs, kv{k.AsString(), v})
		}
		sort.Slice(pairs, func(i, j int) bool { return pairs[i].k < pairs[j].k })
		iters := make([]iteration, 0, len(pairs))
		for _, p := range pairs {
			child := baseCtx.NewChild()
			child.Variables = map[string]cty.Value{
				"each": cty.ObjectVal(map[string]cty.Value{
					"key":   cty.StringVal(p.k),
					"value": p.v,
				}),
			}
			iters = append(iters, iteration{
				name: fmt.Sprintf("%s[%q]", label, p.k),
				ctx:  child,
			})
		}
		return iters, nil

	default:
		return nil, fmt.Errorf("template %q: for_each must be a map, object, or set of strings, got %s", label, ty.FriendlyName())
	}
}

func evalString(attr *hcl.Attribute, ctx *hcl.EvalContext, out *string) error {
	val, diags := attr.Expr.Value(ctx)
	if diags.HasErrors() {
		return diags
	}
	if val.IsNull() || val.Type() != cty.String {
		return fmt.Errorf("%s must be a string", attr.Name)
	}
	*out = val.AsString()
	return nil
}

func localDeps(traversals []hcl.Traversal) ([]string, error) {
	var deps []string
	for _, t := range traversals {
		if t.RootName() != "local" {
			continue
		}
		// A bare `local` (or local[<expression>]) hides which locals it
		// needs, so it could be evaluated before they exist.
		if len(t) < 2 {
			return nil, fmt.Errorf(`refer to other locals as local.<name>; the whole "local" object cannot be used inside locals`)
		}
		switch step := t[1].(type) {
		case hcl.TraverseAttr: // local.name
			deps = append(deps, step.Name)
		case hcl.TraverseIndex: // local["name"]
			if step.Key.Type() == cty.String {
				deps = append(deps, step.Key.AsString())
			}
		}
	}
	return deps, nil
}

func depsResolved(deps []string, resolved map[string]cty.Value) bool {
	for _, d := range deps {
		if _, ok := resolved[d]; !ok {
			return false
		}
	}
	return true
}

func objectOrEmpty(m map[string]cty.Value) cty.Value {
	if len(m) == 0 {
		return cty.EmptyObjectVal
	}
	return cty.ObjectVal(m)
}
