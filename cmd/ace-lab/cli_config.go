package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/knowledge"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

type bundleFlags struct {
	configDir      string
	baseModelsDirs stringSliceFlag
	pluginDirs     stringSliceFlag
}

func (b *bundleFlags) register(fs *flag.FlagSet, defaultDir string) {
	fs.StringVar(&b.configDir, "config-dir", defaultDir, "configuration directory")
	fs.Var(&b.baseModelsDirs, "base-models-dir", "additional base models directory (repeatable)")
	fs.Var(&b.pluginDirs, "plugin-dir", "external drop-in plugin directory or container directory (repeatable)")
}

func (b *bundleFlags) load() (config.Bundle, error) {
	return config.LoadConfigBundleWithPlugins(b.configDir, b.baseModelsDirs, b.pluginDirs)
}

func defaultConfigDir() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "ace-lab")
	}
	if h := os.Getenv("HOME"); h != "" {
		return filepath.Join(h, ".config", "ace-lab")
	}
	return filepath.Join(os.TempDir(), "ace-lab-config")
}

func defaultDataDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "ace-lab")
	}
	if h := os.Getenv("HOME"); h != "" {
		return filepath.Join(h, ".local", "share", "ace-lab")
	}
	return filepath.Join(os.TempDir(), "ace-lab-data")
}

func defaultRuntimeDir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "ace-lab")
	}
	return filepath.Join(os.TempDir(), "ace-lab-run")
}

func coreDBPath(dataDir string) string {
	return filepath.Join(dataDir, "db", "core.db")
}

func applyDaemonDirOverrides(dcfg *config.DaemonConfig, dataDirOverride, runtimeDirOverride, listenOverride, compatOverride string) {
	if newDataDir := strings.TrimSpace(dataDirOverride); newDataDir != "" {
		cleanIfSet := func(p string) string {
			if strings.TrimSpace(p) == "" {
				return ""
			}
			return filepath.Clean(p)
		}
		prevDataDir := cleanIfSet(dcfg.DataDir)
		prevKnowDir := cleanIfSet(dcfg.KnowledgeDir)
		prevVendorDir := cleanIfSet(dcfg.VendorSkillsDir)
		prevArchiveDB := cleanIfSet(dcfg.ArchiveDBPath)
		newDataDir = filepath.Clean(newDataDir)
		dcfg.DataDir = newDataDir
		if prevKnowDir == "" || (prevDataDir != "" && prevKnowDir == filepath.Join(prevDataDir, "knowledge")) {
			dcfg.KnowledgeDir = filepath.Join(newDataDir, "knowledge")
			if prevVendorDir == "" ||
				(prevKnowDir != "" && prevVendorDir == filepath.Join(prevKnowDir, "vendor-skills")) ||
				(prevDataDir != "" && prevVendorDir == filepath.Join(prevDataDir, "knowledge", "vendor-skills")) {
				dcfg.VendorSkillsDir = filepath.Join(dcfg.KnowledgeDir, "vendor-skills")
			}
		}
		if prevArchiveDB != "" && prevDataDir != "" &&
			prevArchiveDB == filepath.Join(prevDataDir, "db", filepath.Base(prevArchiveDB)) {
			dcfg.ArchiveDBPath = filepath.Join(newDataDir, "db", filepath.Base(prevArchiveDB))
		}
	}
	if newRuntimeDir := strings.TrimSpace(runtimeDirOverride); newRuntimeDir != "" {
		dcfg.RuntimeDir = newRuntimeDir
	}
	if strings.TrimSpace(listenOverride) != "" {
		dcfg.ListenAddr = strings.TrimSpace(listenOverride)
	}
	if strings.TrimSpace(compatOverride) != "" {
		dcfg.CompatStatusListen = strings.TrimSpace(compatOverride)
	}
}

func hasKnowledgeEntries(dir string) bool {
	for _, name := range []string{"OWNER_PROFILE.md", "facts.md", "rules", "skills", "vendor-skills"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

func canonicalDirKey(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		return resolved
	}
	return abs
}

func lintKnowledgeDirs(dcfg *config.DaemonConfig, configDir string, checkConfigDir bool, stderr io.Writer) error {
	lintOpts := knowledge.LinterOptionsFromConfig(dcfg, nil)
	// Thread the plugin-provided OWNER_PROFILE.md path so a plugin owner profile is linted
	// for token budget, stale terms, and prose secrets even when knowledge_dir has none.
	if dcfg != nil {
		lintOpts.OwnerProfileFile = strings.TrimSpace(dcfg.OwnerProfileFile)
	}
	linted := make(map[string]bool)
	lintDir := func(dir string, optsForDir knowledge.LinterOptions) error {
		key := canonicalDirKey(dir)
		if linted[key] {
			return nil
		}
		linted[key] = true
		report, lerr := knowledge.LintKnowledgeDir(dir, optsForDir)
		if lerr != nil {
			return lerr
		}
		for _, w := range report.Warnings {
			if _, werr := fmt.Fprintf(stderr, "knowledge warning: %s [%s]: %s\n", w.Path, w.Rule, w.Message); werr != nil {
				return werr
			}
		}
		return report.Err()
	}

	if dcfg.KnowledgeDir != "" {
		info, serr := os.Stat(dcfg.KnowledgeDir)
		if serr == nil {
			if !info.IsDir() {
				if checkConfigDir {
					return fmt.Errorf("check-config: knowledge_dir %s is not a directory", dcfg.KnowledgeDir)
				}
			} else if lerr := lintDir(dcfg.KnowledgeDir, lintOpts); lerr != nil {
				return lerr
			}
		} else if checkConfigDir && !errors.Is(serr, os.ErrNotExist) {
			return fmt.Errorf("check-config: stat knowledge_dir %s: %w", dcfg.KnowledgeDir, serr)
		}
	}
	if checkConfigDir && configDir != "" && (hasKnowledgeEntries(configDir) || lintOpts.OwnerProfileFile != "") {
		optsForDir := lintOpts
		if dcfg.KnowledgeDir == "" || canonicalDirKey(configDir) != canonicalDirKey(dcfg.KnowledgeDir) {
			optsForDir.VendorSkillsDir = ""
		}
		if lerr := lintDir(configDir, optsForDir); lerr != nil {
			return lerr
		}
	}
	return nil
}

func cmdInit(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	configDir := fs.String("config-dir", defaultConfigDir(), "configuration directory")
	dataDir := fs.String("data-dir", defaultDataDir(), "data directory")
	force := fs.Bool("force", false, "overwrite existing template files")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Join(*configDir, "models"), 0o700); err != nil {
		return fmt.Errorf("init: mkdir config dir: %w", err)
	}
	keys := make([]string, 0, len(defaultTemplates))
	for k := range defaultTemplates {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, rel := range keys {
		dst := filepath.Join(*configDir, filepath.FromSlash(rel))
		if !*force {
			if _, err := os.Stat(dst); err == nil {
				continue
			}
		}
		if err := os.WriteFile(dst, []byte(defaultTemplates[rel]), 0o600); err != nil {
			return fmt.Errorf("init: write %s: %w", dst, err)
		}
	}

	for _, sub := range []string{"db", "blobs", "knowledge", "scratch"} {
		if err := os.MkdirAll(filepath.Join(*dataDir, sub), 0o700); err != nil {
			return fmt.Errorf("init: mkdir %s: %w", sub, err)
		}
	}
	blobStore, err := blobs.NewStore(filepath.Join(*dataDir, "blobs"))
	if err != nil {
		return err
	}
	ctx := context.Background()
	store, err := db.Open(ctx, coreDBPath(*dataDir), blobStore)
	if err != nil {
		return err
	}
	if cerr := store.Close(); cerr != nil {
		return cerr
	}
	if _, err := fmt.Fprintf(stdout, "Initialized ace-lab config at %s and data at %s\n", *configDir, *dataDir); err != nil {
		return err
	}
	return nil
}

func validateDaemonListenAuth(dcfg *config.DaemonConfig) error {
	if dcfg == nil {
		return nil
	}
	if err := config.ValidateNonLoopbackAuth(dcfg.ListenAddr, dcfg.AuthTokenFile, dcfg.AllowedOrigins); err != nil {
		return err
	}
	if compat := strings.TrimSpace(dcfg.CompatStatusListen); compat != "" {
		if err := config.ValidateNonLoopbackAuth(compat, dcfg.AuthTokenFile, dcfg.AllowedOrigins); err != nil {
			return fmt.Errorf("compat_status_listen: %w", err)
		}
	}
	return nil
}

func cmdCheckConfig(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("check-config", flag.ContinueOnError)
	var bf bundleFlags
	bf.register(fs, defaultConfigDir())
	listenOverride := fs.String("listen", "", "override listen_addr")
	compatOverride := fs.String("compat-listen", "", "override compat_status_listen")
	authTokenFileOverride := fs.String("auth-token-file", "", "override auth_token_file")
	var projectTOMLs stringSliceFlag
	fs.Var(&projectTOMLs, "project-toml", "path to .ace/project.toml to validate (repeatable)")
	var recipesDirs stringSliceFlag
	fs.Var(&recipesDirs, "recipes-dir", "path to directory of *.toml ACE recipes to validate (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	authTokenFileSet := flagWasSet(fs, "auth-token-file")
	if authTokenFileSet && strings.TrimSpace(*authTokenFileOverride) == "" {
		return errors.New("check-config: --auth-token-file must not be empty")
	}

	bundle, err := bf.load()
	if err != nil {
		return err
	}
	applyDaemonDirOverrides(&bundle.Daemon, "", "", *listenOverride, *compatOverride)
	if authTokenFileSet {
		bundle.Daemon.AuthTokenFile = strings.TrimSpace(*authTokenFileOverride)
	}
	if err := validateDaemonListenAuth(&bundle.Daemon); err != nil {
		return err
	}

	checkedRecipeDirs := make(map[string]bool)
	totalRecipes := 0
	validateRecipesDir := func(dir string, mustExist bool) error {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			return errors.New("check-config: --recipes-dir must not be empty")
		}
		info, serr := os.Lstat(trimmed)
		if serr != nil {
			if !mustExist && errors.Is(serr, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("check-config: stat recipes dir %s: %w", trimmed, serr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("check-config: recipes dir %s must not be a symlink", trimmed)
		}
		if !info.IsDir() {
			return fmt.Errorf("check-config: recipes dir %s is not a directory", trimmed)
		}
		key := canonicalDirKey(trimmed)
		if checkedRecipeDirs[key] {
			return nil
		}
		checkedRecipeDirs[key] = true
		loaded, rerr := config.LoadRecipesDir(trimmed)
		if rerr != nil {
			return fmt.Errorf("check-config: %w", rerr)
		}
		totalRecipes += len(loaded)
		return nil
	}

	for _, rd := range recipesDirs {
		if rerr := validateRecipesDir(rd, true); rerr != nil {
			return rerr
		}
	}
	for _, pt := range projectTOMLs {
		if _, perr := config.LoadProjectRepoConfig(pt); perr != nil {
			return perr
		}
		ptDir := filepath.Dir(pt)
		adjRecipesDir := filepath.Join(ptDir, ".ace", "recipes")
		if filepath.Base(ptDir) == ".ace" {
			adjRecipesDir = filepath.Join(ptDir, "recipes")
		}
		if rerr := validateRecipesDir(adjRecipesDir, false); rerr != nil {
			return rerr
		}
	}
	if err := lintKnowledgeDirs(&bundle.Daemon, bf.configDir, true, stderr); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "OK: %d engine(s), %d profile(s), %d project(s), %d plugin(s), %d project.toml(s), %d recipe(s)\n",
		len(bundle.Engines.Engines), len(bundle.Profiles), len(bundle.Daemon.Projects), len(bundle.Plugins), len(projectTOMLs), totalRecipes); err != nil {
		return err
	}
	return nil
}
