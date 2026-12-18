package cmd

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"filippo.io/age"
	"github.com/pyrxm/jordplate/internal/config"
	"github.com/pyrxm/jordplate/internal/fsguard"
	"github.com/pyrxm/jordplate/internal/render"
	"github.com/spf13/cobra"
)

type renderOptions struct {
	configPath        string
	dryRun            bool
	allowExec         bool
	allowNet          bool
	allowAnyPath      bool
	ageIdentityFiles  []string
	agePassphraseFile string
}

var renderOpts renderOptions

// foldCaseDest makes the duplicate-destination check ignore letter case, as
// the default filesystems on macOS and Windows do.
// shortcut: decided by OS, not by the actual filesystem; a case-sensitive APFS
// volume or a casefolded ext4 one gets the other OS's rule.
var foldCaseDest = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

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

	// Dry-run never decrypts, so it needs no key and ignores the key flags.
	var ids []age.Identity
	if !o.dryRun {
		if ids, err = loadAgeIdentities(o.ageIdentityFiles, o.agePassphraseFile); err != nil {
			return err
		}
	}

	cfg, err := config.Load(absCfg, config.Options{
		AllowExec:     o.allowExec,
		AllowNet:      o.allowNet,
		FS:            fsys,
		AgeIdentities: ids,
		DryRun:        o.dryRun,
	})
	if err != nil {
		return err
	}

	// Reject out-of-tree paths before running hooks or writing anything, so a
	// bad config fails without partial output. Symlink escapes are caught
	// later, when the file is actually opened.
	writers := map[string]string{} // resolved destination -> template name
	for _, tpl := range cfg.Templates {
		if !tpl.Enabled {
			continue
		}
		dest := fsys.Resolve(tpl.Destination)
		key := dest
		if foldCaseDest {
			key = strings.ToLower(dest)
		}
		if other, ok := writers[key]; ok {
			return fmt.Errorf("templates '%s' and '%s' both write %s", other, tpl.Name, dest)
		}
		writers[key] = tpl.Name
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

	// Render everything before writing anything, so a template error leaves
	// existing output untouched.
	outs := make([]string, len(cfg.Templates))
	for i, tpl := range cfg.Templates {
		if !tpl.Enabled {
			continue
		}
		out, err := render.Render(fsys, tpl.Source, tpl.Values)
		if err != nil {
			return fmt.Errorf("render template '%s': %w", tpl.Name, err)
		}
		outs[i] = out
	}

	for i, tpl := range cfg.Templates {
		if !tpl.Enabled {
			fmt.Fprintf(stdout, "skipped '%s' (disabled)\n", tpl.Name)
			continue
		}
		dest := fsys.Resolve(tpl.Destination)
		out := outs[i]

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
			// Name only, as in a real run: dry-run previews often run in CI.
			fmt.Fprintf(stdout, "would run %s '%s'\n", kind, h.Name)
		}
		return nil
	}
	if !allowExec {
		fmt.Fprintf(stderr, "skipping %d %s(s); pass --allow-exec to run them\n", len(hooks), kind)
		return nil
	}
	for _, h := range hooks {
		// Name only: the command can carry secrets and stdout often lands in CI logs.
		fmt.Fprintf(stdout, "running %s '%s'\n", kind, h.Name)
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
	f.StringArrayVar(&renderOpts.ageIdentityFiles, "age-identity", nil, "age identity file for decrypt() (key pairs); repeatable")
	f.StringVar(&renderOpts.agePassphraseFile, "age-passphrase-file", "", "file containing the passphrase for decrypt()")
	rootCmd.AddCommand(renderCmd)
}

// loadAgeIdentities reads the key files given by --age-identity (repeatable) and
// --age-passphrase-file. They come from whoever runs jordplate (for example a
// Kubernetes CSI mount), not from the config, so they are read directly
// rather than through the config-directory guard.
func loadAgeIdentities(identityFiles []string, passphraseFile string) ([]age.Identity, error) {
	var ids []age.Identity
	for _, path := range identityFiles {
		f, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("--age-identity: %w", err)
		}
		parsed, err := age.ParseIdentities(f)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("--age-identity %s: %w", path, err)
		}
		ids = append(ids, parsed...)
	}
	if passphraseFile != "" {
		b, err := os.ReadFile(passphraseFile)
		if err != nil {
			return nil, fmt.Errorf("--age-passphrase-file: %w", err)
		}
		// One trailing newline is almost always an artefact of how the file
		// was written (echo, editors), not part of the passphrase.
		pass := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
		id, err := age.NewScryptIdentity(pass)
		if err != nil {
			return nil, fmt.Errorf("--age-passphrase-file: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, nil
}
