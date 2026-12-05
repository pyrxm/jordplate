package cmd

import (
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/pyrxm/jordplate/internal/config"
	"github.com/pyrxm/jordplate/internal/fsguard"
	"github.com/pyrxm/jordplate/internal/render"
	"github.com/spf13/cobra"
)

type renderOptions struct {
	configPath   string
	dryRun       bool
	allowExec    bool
	allowNet     bool
	allowAnyPath bool
}

var renderOpts renderOptions

var renderCmd = &cobra.Command{
	Use:   "render",
	Short: "Render templates declared in an HCL configuration file",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runRender(cmd.OutOrStdout(), cmd.ErrOrStderr(), renderOpts)
	},
}

func runRender(stdout, stderr io.Writer, o renderOptions) error {
	absCfg, err := filepath.Abs(o.configPath)
	if err != nil {
		return fmt.Errorf("resolve config path: %w", err)
	}
	baseDir := filepath.Dir(absCfg)

	// All file access during this run (HCL file functions, template sources
	// and includes, rendered outputs) goes through fsys, which keeps it inside
	// baseDir unless --allow-any-path is set.
	fsys, err := fsguard.Open(baseDir, o.allowAnyPath)
	if err != nil {
		return err
	}
	defer fsys.Close()

	cfg, err := config.Load(absCfg, config.Options{
		AllowExec: o.allowExec,
		AllowNet:  o.allowNet,
		FS:        fsys,
	})
	if err != nil {
		return err
	}

	// Reject out-of-tree paths before running hooks or writing anything, so a
	// bad config fails without partial output. Symlink escapes are caught
	// later, when the file is actually opened.
	for _, tpl := range cfg.Templates {
		if !tpl.Enabled {
			continue
		}
		if err := fsys.Check(tpl.Source); err != nil {
			return fmt.Errorf("template '%s' source: %w", tpl.Name, err)
		}
		if err := fsys.Check(tpl.Destination); err != nil {
			return fmt.Errorf("template '%s' destination: %w", tpl.Name, err)
		}
	}

	if err := runHooks(stdout, stderr, "pre_hook", cfg.PreHooks, baseDir, o.allowExec, o.dryRun); err != nil {
		return err
	}

	for _, tpl := range cfg.Templates {
		if !tpl.Enabled {
			fmt.Fprintf(stdout, "skipped '%s' (disabled)\n", tpl.Name)
			continue
		}
		dest := fsys.Resolve(tpl.Destination)

		out, err := render.Render(fsys, tpl.Source, tpl.Values)
		if err != nil {
			return fmt.Errorf("render template '%s': %w", tpl.Name, err)
		}

		if o.dryRun {
			fmt.Fprintf(stdout, "# template '%s' -> %s\n%s\n", tpl.Name, dest, out)
			continue
		}

		if err := fsys.WriteFile(dest, []byte(out), 0o644); err != nil {
			return fmt.Errorf("write template '%s': %w", tpl.Name, err)
		}
		fmt.Fprintf(stdout, "rendered '%s' -> %s\n", tpl.Name, dest)
	}

	return runHooks(stdout, stderr, "post_hook", cfg.PostHooks, baseDir, o.allowExec, o.dryRun)
}

// runHooks executes a list of hooks in the order returned by config.Load.
// Output is streamed live to the caller's stdout/stderr. Hooks are skipped
// (with a notice) when allowExec is false or dryRun is true.
func runHooks(stdout, stderr io.Writer, kind string, hooks []config.Hook, baseDir string, allowExec, dryRun bool) error {
	if len(hooks) == 0 {
		return nil
	}
	if dryRun {
		for _, h := range hooks {
			fmt.Fprintf(stdout, "would run %s '%s': %s\n", kind, h.Name, strings.Join(h.Command, " "))
		}
		return nil
	}
	if !allowExec {
		fmt.Fprintf(stderr, "skipping %d %s(s); pass --allow-exec to run them\n", len(hooks), kind)
		return nil
	}
	for _, h := range hooks {
		fmt.Fprintf(stdout, "running %s '%s': %s\n", kind, h.Name, strings.Join(h.Command, " "))
		c := exec.Command(h.Command[0], h.Command[1:]...)
		c.Dir = baseDir
		c.Stdout = stdout
		c.Stderr = stderr
		if err := c.Run(); err != nil {
			return fmt.Errorf("%s '%s' failed: %w", kind, h.Name, err)
		}
	}
	return nil
}

func init() {
	f := renderCmd.Flags()
	f.StringVarP(&renderOpts.configPath, "config", "c", "jordplate.hcl", "path to HCL configuration file")
	f.BoolVar(&renderOpts.dryRun, "dry-run", false, "print rendered output instead of writing files")
	f.BoolVar(&renderOpts.allowExec, "allow-exec", false, "allow exec() and pre_hook/post_hook blocks to run external commands")
	f.BoolVar(&renderOpts.allowNet, "allow-net", false, "allow url_get() to make HTTP requests")
	f.BoolVar(&renderOpts.allowAnyPath, "allow-any-path", false, "allow template paths, includes and file functions to reach outside the config file's directory")
	rootCmd.AddCommand(renderCmd)
}
