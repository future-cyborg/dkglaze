// Package config provides configuration utilities.
package config //nolint:revive // max-public-structs: this package intentionally exports all config types

import (
	"bytes"
	"context"
	_ "embed"
	goerrors "errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/the4thamigo-uk/conflate"
	"gopkg.in/yaml.v3"

	"github.com/future-cyborg/dkglaze/internal/errors"
	"github.com/future-cyborg/dkglaze/internal/logger"
)

//go:embed schema.json
var schema []byte

//go:embed default.yml
var defaultConfig []byte

var (
	errRunArgCommand     = goerrors.New("failed to run command for arg")
	errBothValueAndCmd   = goerrors.New("arg cannot have both value and cmd set")
	errMissingValueOrCmd = goerrors.New("arg must have either value or cmd set")
	errUnknownProfile    = goerrors.New("unknown profile")
	errUnknownFeature    = goerrors.New("unknown feature")
	errDefaultProfile    = goerrors.New("defaults.profile references unknown profile")
	errProfileCycle      = goerrors.New("profile extends cycle detected")

	// ErrLocalNameCollision is returned when a local config name collides with a global one.
	ErrLocalNameCollision = goerrors.New("name already defined in global config")

	// ErrLocalShellNotTrusted is returned when a feature from the project-local config
	// defines run.args/run.mounts (which are shell-expanded) without the caller
	// having opted in to trusting the local config.
	ErrLocalShellNotTrusted = goerrors.New(
		"local config defines run.args/run.mounts that require shell expansion; " +
			"pass --trust only if you trust this project's .dkglaze.yml",
	)
)

// Config represents the configuration.
type Config struct {
	Defaults Defaults           `yaml:"defaults"`
	Features map[string]Feature `yaml:"features"`
	Profiles map[string]Profile `yaml:"profiles"`

	// localProv records which names were merged in from the project-local
	// config by MergeLocal. Nil when no local config has been merged.
	localProv *LocalProvenance
}

// Defaults represents configuration for the default values.
type Defaults struct {
	Suffix  string `yaml:"suffix"`
	Profile string `yaml:"profile"`
}

// DefaultMountPriority is the mount priority assigned to a feature that does
// not set mount_priority.
const DefaultMountPriority = 100

// Feature represents a named bundle of build and run configuration.
type Feature struct {
	Build Build `yaml:"build"`
	Run   Run   `yaml:"run"`
	// MountPriority ranks this feature's mounts when they collide on a
	// container destination with another feature's mount: lower numbers win.
	// Nil (unset) behaves as DefaultMountPriority. Pointer so an explicit 0
	// (highest possible priority) is distinguishable from "not set".
	MountPriority *int `yaml:"mount_priority,omitempty" json:"mount_priority,omitempty"`
}

// mountPriority returns the effective mount priority of f.
func (f *Feature) mountPriority() int {
	if f.MountPriority == nil {
		return DefaultMountPriority
	}

	return *f.MountPriority
}

// MountEntry pairs a mount string with the name and priority of the
// feature that contributed it, so DedupeMounts can resolve destination
// collisions by priority instead of only by order.
type MountEntry struct {
	Feature  string
	Mount    string
	Priority int
}

// Profile represents a named combination of features. If Extends names
// another profile, that profile's resolved feature list is prepended before
// this profile's own Features, so a profile only needs to list what it adds.
type Profile struct {
	Extends  string   `yaml:"extends,omitempty"`
	Features []string `yaml:"features"`
}

// LocalFeature represents a named run-only bundle that may be defined in the
// project-local config file. It intentionally has no Build field: local
// features cannot contribute build templates or build args.
type LocalFeature struct {
	Run Run `yaml:"run"`
	// MountPriority ranks this feature's mounts when they collide on a
	// container destination with another feature's mount: lower numbers win.
	// Nil (unset) behaves as DefaultMountPriority. Pointer so an explicit 0
	// (highest possible priority) is distinguishable from "not set".
	MountPriority *int `yaml:"mount_priority,omitempty" json:"mount_priority,omitempty"`
}

// LocalConfig represents the project-local config file ($PWD/.dkglaze.yml).
// It is parsed independently of the global Config — not validated against
// schema.json and not merged via conflate.
type LocalConfig struct {
	Defaults LocalDefaults           `yaml:"defaults"`
	Features map[string]LocalFeature `yaml:"features"`
	Profiles map[string]Profile      `yaml:"profiles"`
}

// LocalDefaults represents default-selection configuration that may be set in
// the project-local config file. Unlike the global Defaults, there is no
// Suffix override — only which profile to activate when -p is not given.
type LocalDefaults struct {
	Profile string `yaml:"profile"`
}

// LocalProvenance records which feature/profile names in a merged Config
// originated from the local project-tree config file, plus whether the
// active default profile was selected via the local config's
// defaults.profile rather than the global config's.
type LocalProvenance struct {
	Features         map[string]bool
	Profiles         map[string]bool
	DefaultFromLocal bool
}

// Build represents build configuration.
type Build struct {
	Templates []string   `yaml:"templates"`
	Args      []BuildArg `yaml:"args"`
}

// BuildArg represents a build argument.
type BuildArg struct {
	Key   string `yaml:"key"`
	Value string `yaml:"value"`
	Cmd   string `yaml:"cmd"`
}

// Run represents run configuration.
type Run struct {
	Args   []string `yaml:"args"`
	Mounts []string `yaml:"mounts"`
}

// ResolvedConfig is the flat, merged result of applying a profile.
type ResolvedConfig struct {
	Suffix string
	Build  Build
	Run    Run
	// Warnings holds warnings generated while resolving the profile, e.g. a
	// dropped duplicate-destination mount. Callers should surface these to
	// the user.
	Warnings []string

	// mountEntries is the raw, not-yet-deduplicated list of every mount
	// contributed so far, in the order each was added. Run.Mounts and
	// Warnings are always recomputed from this via AppendMounts, so every
	// mount source for one invocation (profile features, then -f features)
	// participates in the same priority-based dedup pass.
	mountEntries []MountEntry
}

// AppendMounts adds entries to the resolved config's raw mount list and
// recomputes Run.Mounts and Warnings from the full accumulated list.
// Always use this instead of appending directly to Run.Mounts, so mounts
// from every source (e.g. a profile's own features, plus any -f features
// added afterward) are deduplicated together by destination and priority
// rather than in separate, inconsistent passes.
func (resolved *ResolvedConfig) AppendMounts(entries ...MountEntry) {
	resolved.mountEntries = append(resolved.mountEntries, entries...)
	resolved.Run.Mounts, resolved.Warnings = DedupeMounts(resolved.mountEntries)
}

// Paths represents the config files and directories.
type Paths struct {
	ConfigDir    string
	ConfigFile   string
	TemplatesDir string
}

// InitConfig creates the config file if it doesn't exist.
func InitConfig() error {
	configFiles, err := GetConfigPaths()
	if err != nil {
		return errors.Wrap(err)
	}

	err = os.MkdirAll(configFiles.ConfigDir, 0o750)
	if err != nil {
		return errors.Wrap(err)
	}

	// if exists print message
	_, err = os.Stat(configFiles.ConfigFile)
	if err == nil {
		logger.PrintColorF(logger.Yellow, "config file already exists at %s", configFiles.ConfigFile)
	} else {
		err = os.WriteFile(configFiles.ConfigFile, defaultConfig, 0o600)
		if err != nil {
			return errors.Wrap(err)
		}

		logger.PrintColorF(logger.Green, "config file created at %s", configFiles.ConfigFile)
		logger.PrintColor(logger.Yellow, "this file has blank values by default. It must be edited to be useful")
	}

	err = os.MkdirAll(configFiles.TemplatesDir, 0o750)
	if err != nil {
		return errors.Wrap(err)
	}

	return nil
}

// LoadConfig loads and validates the config file.
func LoadConfig() (*Config, error) {
	cfg, err := unmarshalConfig()
	if err != nil {
		return nil, err
	}

	if _, ok := cfg.Profiles[cfg.Defaults.Profile]; !ok {
		return nil, errors.Wrap(fmt.Errorf("%w: %q", errDefaultProfile, cfg.Defaults.Profile))
	}

	return cfg, nil
}

func unmarshalConfig() (*Config, error) {
	configFiles, err := GetConfigPaths()
	if err != nil {
		return nil, errors.Wrap(err)
	}

	c, err := loadAndValidate(configFiles.ConfigFile)
	if err != nil {
		return nil, errors.Wrap(err)
	}

	var cfg Config

	if err = c.Unmarshal(&cfg); err != nil {
		return nil, errors.Wrap(err)
	}

	return &cfg, nil
}

func loadAndValidate(configFile string) (*conflate.Conflate, error) {
	c, err := conflate.FromFiles(configFile)
	if err != nil {
		return nil, errors.Wrap(err)
	}

	s, err := conflate.NewSchemaData(schema)
	if err != nil {
		return nil, errors.Wrap(err)
	}

	err = c.Validate(s)
	if err != nil {
		return nil, errors.Wrap(err)
	}

	return c, nil
}

// GetConfigPaths returns the config files and directories.
func GetConfigPaths() (Paths, error) {
	configDir := os.Getenv("DKGLAZE_CONFIG_DIR")
	if configDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Paths{}, errors.Wrap(err)
		}

		configDir = filepath.Join(home, ".config", "dkglaze")
	}

	return Paths{
		ConfigDir:    configDir,
		ConfigFile:   filepath.Join(configDir, "config.yml"),
		TemplatesDir: filepath.Join(configDir, "templates"),
	}, nil
}

// GetLocalConfigPath returns the path to the project-local config file and whether
// the path was explicitly set via the DKGLAZE_LOCAL_CONFIG environment variable.
// If the env var is set, the path is explicit and a missing file is an error.
// If the env var is not set, the path defaults to $PWD/.dkglaze.yml and a missing
// file is a silent no-op (not an error).
func GetLocalConfigPath() (path string, explicit bool, err error) {
	envPath := os.Getenv("DKGLAZE_LOCAL_CONFIG")
	if envPath != "" {
		return envPath, true, nil
	}

	cwd, err := os.Getwd()
	if err != nil {
		return "", false, errors.Wrap(err)
	}

	return filepath.Join(cwd, ".dkglaze.yml"), false, nil
}

// LoadLocalConfig loads the project-local config file. It is parsed independently
// of the global Config — not validated against schema.json and not merged via
// conflate. Strict YAML decoding rejects unknown fields.
func LoadLocalConfig() (*LocalConfig, error) {
	path, explicit, err := GetLocalConfigPath()
	if err != nil {
		return nil, errors.Wrap(err)
	}

	data, err := os.ReadFile(path) //nolint:gosec // path is from env var or cwd, user-controlled
	if err != nil {
		if goerrors.Is(err, os.ErrNotExist) && !explicit {
			// Default path (.dkglaze.yml in cwd) not found is not an error.
			return &LocalConfig{}, nil
		}

		return nil, errors.Wrap(err)
	}

	var local LocalConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&local); err != nil {
		return nil, errors.Wrap(err)
	}

	return &local, nil
}

// MergeLocal merges local into conf, erroring if any local feature or
// profile name collides with an existing global one. It returns a
// LocalProvenance recording which names came from local.
func (conf *Config) MergeLocal(local *LocalConfig) (*LocalProvenance, error) {
	prov := &LocalProvenance{Features: map[string]bool{}, Profiles: map[string]bool{}}
	for name, lf := range local.Features {
		if _, exists := conf.Features[name]; exists {
			return nil, errors.Wrap(fmt.Errorf("%w: feature %q", ErrLocalNameCollision, name))
		}
		if conf.Features == nil {
			conf.Features = map[string]Feature{}
		}
		conf.Features[name] = Feature{Run: lf.Run, MountPriority: lf.MountPriority}
		prov.Features[name] = true
	}
	for name, lp := range local.Profiles {
		if _, exists := conf.Profiles[name]; exists {
			return nil, errors.Wrap(fmt.Errorf("%w: profile %q", ErrLocalNameCollision, name))
		}
		if conf.Profiles == nil {
			conf.Profiles = map[string]Profile{}
		}
		conf.Profiles[name] = lp
		prov.Profiles[name] = true
	}

	if err := conf.applyLocalDefaultProfile(local, prov); err != nil {
		return nil, err
	}

	conf.localProv = prov

	return prov, nil
}

// applyLocalDefaultProfile makes the local defaults.profile, if set, the active
// default profile and records that it came from the local config.
func (conf *Config) applyLocalDefaultProfile(local *LocalConfig, prov *LocalProvenance) error {
	if local.Defaults.Profile == "" {
		return nil
	}

	if _, ok := conf.Profiles[local.Defaults.Profile]; !ok {
		return errors.Wrap(fmt.Errorf("%w: %q", errDefaultProfile, local.Defaults.Profile))
	}

	conf.Defaults.Profile = local.Defaults.Profile
	prov.DefaultFromLocal = true

	return nil
}

// ResolveProfile merges the named profile's features in order and evaluates
// cmd-type build args. Use ResolveProfileNoArgs when build args are not needed.
//
// trustLocal permits run.args/run.mounts from the project-local config to be
// shell-expanded. When false, a local feature with non-empty run.args or
// run.mounts makes this return ErrLocalShellNotTrusted before anything is executed.
func (conf *Config) ResolveProfile(ctx context.Context, name string, trustLocal bool) (*ResolvedConfig, error) {
	resolved, err := conf.mergeProfile(ctx, name, trustLocal)
	if err != nil {
		return nil, err
	}

	if err = resolved.populateArgs(ctx); err != nil {
		return nil, errors.Wrap(err)
	}

	if err = resolved.expandRunArgs(ctx); err != nil {
		return nil, errors.Wrap(err)
	}

	return resolved, nil
}

// ResolveProfileNoArgs merges the named profile's features without evaluating
// cmd-type build args. Use this for the run command. See ResolveProfile for
// the meaning of trustLocal.
func (conf *Config) ResolveProfileNoArgs(ctx context.Context, name string, trustLocal bool) (*ResolvedConfig, error) {
	resolved, err := conf.mergeProfile(ctx, name, trustLocal)
	if err != nil {
		return nil, err
	}

	if err = resolved.expandRunArgs(ctx); err != nil {
		return nil, errors.Wrap(err)
	}

	return resolved, nil
}

// ResolveFeatureRunOnly looks up a named feature in conf.Features and returns its
// expanded Run.Args and its expanded mounts as MountEntry values tagged with
// the feature name and effective mount priority, so callers can feed them to
// AppendMounts for priority-aware dedup. Build content is ignored by the
// caller; hasBuild reports whether the feature had non-empty Build content, so
// callers can warn. Returns errUnknownFeature if the feature name is not found.
// See ResolveProfile for the meaning of trustLocal; ErrLocalShellNotTrusted is
// returned for an untrusted local feature with run.args/run.mounts.
//
//nolint:revive // function-result-limit: args/mounts/hasBuild/err are clearer as separate return values
func (conf *Config) ResolveFeatureRunOnly(
	ctx context.Context, name string, trustLocal bool,
) (args []string, mounts []MountEntry, hasBuild bool, err error) {
	feature, ok := conf.Features[name]
	if !ok {
		return nil, nil, false, errors.Wrap(fmt.Errorf("%w: %s", errUnknownFeature, name))
	}

	hasBuild = len(feature.Build.Templates) > 0 || len(feature.Build.Args) > 0

	if err := conf.requireLocalShellTrust(name, &feature, trustLocal); err != nil {
		return nil, nil, hasBuild, err
	}

	expandedArgs, err := expandRunArgList(ctx, feature.Run.Args)
	if err != nil {
		return nil, nil, hasBuild, errors.Wrap(err)
	}

	expandedMounts, err := expandMounts(ctx, feature.Run.Mounts)
	if err != nil {
		return nil, nil, hasBuild, errors.Wrap(err)
	}

	mounts = make([]MountEntry, 0, len(expandedMounts))
	for _, m := range expandedMounts {
		mounts = append(mounts, MountEntry{Feature: name, Mount: m, Priority: feature.mountPriority()})
	}

	return expandedArgs, mounts, hasBuild, nil
}

// ProfileChain returns the ordered list of profile names starting with name
// and following each ancestor's Extends field, ending at the root profile
// that does not extend anything (chain[0] is name itself). Returns
// errUnknownProfile if name or any ancestor is not defined, and
// errProfileCycle if the chain revisits a name.
func (conf *Config) ProfileChain(name string) ([]string, error) {
	var chain []string

	visited := map[string]bool{}

	for current := name; current != ""; {
		if visited[current] {
			return nil, errors.Wrap(fmt.Errorf("%w: %s", errProfileCycle, current))
		}

		visited[current] = true

		profile, ok := conf.Profiles[current]
		if !ok {
			return nil, errors.Wrap(fmt.Errorf("%w: %s", errUnknownProfile, current))
		}

		chain = append(chain, current)
		current = profile.Extends
	}

	return chain, nil
}

// ResolveFeatureNames returns the ordered, flattened list of feature names for
// the named profile, expanding any Extends chain: the most distant ancestor's
// own Features come first, followed by each descendant's own Features in
// turn, ending with the named profile's own Features last. This lets a
// profile "extend" another and only list what it adds.
func (conf *Config) ResolveFeatureNames(name string) ([]string, error) {
	chain, err := conf.ProfileChain(name)
	if err != nil {
		return nil, err
	}

	var names []string

	for i := len(chain) - 1; i >= 0; i-- {
		names = append(names, conf.Profiles[chain[i]].Features...)
	}

	return names, nil
}

func (conf *Config) mergeProfile(ctx context.Context, name string, trustLocal bool) (*ResolvedConfig, error) {
	featureNames, err := conf.ResolveFeatureNames(name)
	if err != nil {
		return nil, err
	}

	resolved := &ResolvedConfig{Suffix: conf.Defaults.Suffix + "-" + name}

	var entries []MountEntry

	for _, featureName := range featureNames {
		feature, ok := conf.Features[featureName]
		if !ok {
			return nil, errors.Wrap(fmt.Errorf("%w: %s", errUnknownFeature, featureName))
		}

		if err := conf.requireLocalShellTrust(featureName, &feature, trustLocal); err != nil {
			return nil, err
		}

		resolved.Build.Templates = append(resolved.Build.Templates, feature.Build.Templates...)
		resolved.Build.Args = append(resolved.Build.Args, feature.Build.Args...)
		resolved.Run.Args = append(resolved.Run.Args, feature.Run.Args...)

		mounts, err := expandMounts(ctx, feature.Run.Mounts)
		if err != nil {
			return nil, errors.Wrap(err)
		}

		for _, m := range mounts {
			entries = append(entries, MountEntry{Feature: featureName, Mount: m, Priority: feature.mountPriority()})
		}
	}

	resolved.AppendMounts(entries...)

	return resolved, nil
}

// requireLocalShellTrust fails closed when the named feature came from the
// project-local config and carries run.args/run.mounts (which are shell-expanded)
// but the caller has not opted in with trustLocal. It must be called before any
// expansion of the feature's Run values so that nothing is executed.
//
//nolint:revive // flag-parameter: trustLocal is the explicit opt-in gate and reads clearest as a bool
func (conf *Config) requireLocalShellTrust(name string, feature *Feature, trustLocal bool) error {
	if trustLocal || conf.localProv == nil || !conf.localProv.Features[name] {
		return nil
	}

	if len(feature.Run.Args) == 0 && len(feature.Run.Mounts) == 0 {
		return nil
	}

	path, _, err := GetLocalConfigPath()
	if err != nil {
		path = "(unknown path)"
	}

	return errors.Wrap(fmt.Errorf("%w: feature %q in local config %s", ErrLocalShellNotTrusted, name, path))
}

// DedupeMounts returns the mount strings from entries with duplicate
// container destinations removed: for each destination, the entry with
// the lowest Priority wins; ties are broken by earliest position in
// entries. It returns the surviving mounts in their original relative
// order, plus one warning per dropped entry naming the destination, the
// feature/mount/priority that was kept, and the feature/mount/priority
// that was dropped.
func DedupeMounts(entries []MountEntry) (deduped, warnings []string) {
	best := make(map[string]int, len(entries)) // destination -> winning index

	for i, e := range entries {
		dest := mountDestination(e.Mount)

		j, ok := best[dest]
		if !ok || e.Priority < entries[j].Priority {
			best[dest] = i
		}
	}

	for i, e := range entries {
		dest := mountDestination(e.Mount)
		w := entries[best[dest]]

		if best[dest] == i {
			deduped = append(deduped, e.Mount)

			continue
		}

		warnings = append(warnings, fmt.Sprintf(
			"mount destination %q: keeping %q from feature %q (priority %d); dropping %q from feature %q (priority %d)",
			dest, w.Mount, w.Feature, w.Priority, e.Mount, e.Feature, e.Priority))
	}

	return deduped, warnings
}

// mountDestination returns the container-side path of a docker --volume/-v
// style mount string ("source:destination[:options]"). A mount string with
// no ':' is a bare path (anonymous/named volume shorthand) and is its own
// destination.
func mountDestination(mount string) string {
	parts := strings.SplitN(mount, ":", 3)
	if len(parts) == 1 {
		return parts[0]
	}

	return parts[1]
}

func expandMounts(ctx context.Context, mounts []string) ([]string, error) {
	var result []string

	for _, m := range mounts {
		parts, err := expandMountString(ctx, m)
		if err != nil {
			return nil, err
		}

		result = append(result, parts...)
	}

	return result, nil
}

func (resolved *ResolvedConfig) populateArgs(ctx context.Context) error {
	for i := range resolved.Build.Args {
		arg := &resolved.Build.Args[i]

		value, err := populateArg(ctx, arg.Value, arg.Cmd, arg)
		if err != nil {
			return err
		}

		arg.Value = value
	}

	return nil
}

func populateArg(ctx context.Context, value, cmd string, buildArg *BuildArg) (string, error) {
	if value != "" && cmd != "" {
		return "", errors.Wrap(errBothValueAndCmd, buildArg)
	}

	if value == "" && cmd == "" {
		return "", errors.Wrap(errMissingValueOrCmd, buildArg)
	}

	if value != "" {
		return value, nil
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	//nolint:gosec // command is sourced from user's config file
	execCmd := exec.CommandContext(ctx, "sh", "-c", cmd)
	execCmd.Env = os.Environ()

	var stderr bytes.Buffer

	execCmd.Stderr = &stderr

	output, err := execCmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", errors.Wrap(fmt.Errorf("%w: %s", errRunArgCommand, msg), buildArg)
		}

		return "", errors.Wrap(errRunArgCommand, buildArg)
	}

	return strings.TrimSpace(string(output)), nil
}

func (resolved *ResolvedConfig) expandRunArgs(ctx context.Context) error {
	expanded, err := expandRunArgList(ctx, resolved.Run.Args)
	if err != nil {
		return err
	}

	resolved.Run.Args = expanded

	return nil
}

func expandRunArgList(ctx context.Context, args []string) ([]string, error) {
	var result []string

	for _, arg := range args {
		parts, err := shellExpandWordSplit(ctx, arg)
		if err != nil {
			return nil, err
		}

		result = append(result, parts...)
	}

	return result, nil
}

func expandMountString(ctx context.Context, s string) ([]string, error) {
	return shellExpand(ctx, fmt.Sprintf("set -eu; __v=%s; printf '%%s\\n' \"$__v\"", s))
}

func shellExpandWordSplit(ctx context.Context, s string) ([]string, error) {
	return shellExpand(ctx, fmt.Sprintf("set -eu; printf '%%s\\n' %s", s))
}

// shellExpand runs script through bash and returns the newline-separated output
// as a slice. The caller is responsible for constructing the script with the
// appropriate quoting for word-split vs no-split behavior.
func shellExpand(ctx context.Context, script string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	//nolint:gosec // command is sourced from user's config file
	execCmd := exec.CommandContext(ctx, "bash", "-c", script)
	execCmd.Env = os.Environ()

	var stderr bytes.Buffer

	execCmd.Stderr = &stderr

	output, err := execCmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, errors.Wrap(fmt.Errorf("%w: %s", errRunArgCommand, msg))
		}

		return nil, errors.Wrap(errRunArgCommand)
	}

	var parts []string

	for _, p := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if p != "" {
			parts = append(parts, p)
		}
	}

	return parts, nil
}
