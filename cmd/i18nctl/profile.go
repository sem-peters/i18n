package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sempeters/i18n/api/client"
)

// Named-profile configuration for i18nctl (P2-011, requirements CLT-004,
// CLT-005, ARC-005). Profiles bind a name to a server URL and an
// authentication method; secrets never live in the config file — they live in
// the protected token store (tokenstore.go) or in environment variables.
//
// # Storage layout and permissions (CLT-005, SEC-001)
//
//   - Config directory:  <configDir>          (0700)
//   - Config file:       <configDir>/config.json  (0600) — non-secret profile
//     metadata only (name, server URL, auth method, storage backend).
//   - Token directory:   <configDir>/tokens/  (0700)
//   - Token files:       <configDir>/tokens/<profile>.json  (0600) — secrets.
//
// The default config directory is $I18NCTL_CONFIG_DIR when set, otherwise
// ~/.config/i18nctl. Profile names are never server identity subjects and
// profiles never share token caches (ADR-0021 section 5.3).

const (
	// configDirMode is the required permission for the config and token
	// directories: owner-only.
	configDirMode = 0o700
	// configFileMode is the required permission for every file that can hold
	// credentials or profile metadata: owner read/write only (CLT-005:
	// "OS keyring or 0600 storage").
	configFileMode = 0o600

	defaultConfigDirName = ".config/i18nctl"
	configFileName       = "config.json"
	tokensDirName        = "tokens"
)

// profileNamePattern constrains profile names to a stable, filesystem-safe
// grammar: 1-64 characters of lowercase ASCII, digits, hyphens, and
// underscores, starting with a letter or digit. Profile names appear in the
// stable cli-token-output-v1 envelope (maxLength 64).
var profileNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// AuthMethod is the authentication method of one profile. It mirrors the
// cli-token-output-v1 schema enum.
type AuthMethod string

const (
	// AuthMethodAPIKey authenticates with an application API key
	// ("i18n_k_...", P2-004) from the token store or an environment variable.
	AuthMethodAPIKey AuthMethod = "api-key"
	// AuthMethodLocal authenticates with a first-party CLI token family
	// issued by the local-login flow (ADR-0021 section 5.1).
	AuthMethodLocal AuthMethod = "local"
	// AuthMethodOIDCDevice authenticates with a first-party CLI token family
	// issued by the OIDC device authorization flow (ADR-0021 section 4).
	AuthMethodOIDCDevice AuthMethod = "oidc-device"
)

// StorageBackend identifies where a profile's secrets are held. It mirrors
// the cli-token-output-v1 schema enum.
type StorageBackend string

const (
	// StorageBackendFile0600 stores secrets in a 0600 file inside the 0700
	// token directory.
	StorageBackendFile0600 StorageBackend = "file-0600"
	// StorageBackendEnvironment reads the secret from an environment variable
	// on every use; nothing is persisted.
	StorageBackendEnvironment StorageBackend = "environment"
	// StorageBackendOSKeyring is reserved for the OS keyring backend; the
	// pure-Go build reports file-0600 instead (ADR-0039).
	StorageBackendOSKeyring StorageBackend = "os-keyring"
)

// Profile is one named profile's non-secret metadata.
type Profile struct {
	Name           string         `json:"name"`
	ServerURL      string         `json:"serverUrl"`
	AuthMethod     AuthMethod     `json:"authMethod"`
	StorageBackend StorageBackend `json:"storageBackend"`
	// EnvVar names the environment variable that carries the secret when
	// StorageBackend is "environment" (for example "I18N_API_KEY"). It never
	// holds the secret itself.
	EnvVar string `json:"envVar,omitempty"`
}

// configFile is the on-disk config.json shape.
type configFile struct {
	SchemaVersion int                `json:"schemaVersion"`
	Current       string             `json:"current"`
	Profiles      map[string]Profile `json:"profiles"`
}

// ValidateProfileName rejects profile names outside the stable grammar.
func ValidateProfileName(name string) error {
	if !profileNamePattern.MatchString(name) {
		return fmt.Errorf("invalid profile name %q: must match %s", name, profileNamePattern)
	}
	return nil
}

// defaultConfigDir returns the default configuration directory:
// $I18NCTL_CONFIG_DIR when set, otherwise ~/.config/i18nctl.
func defaultConfigDir() (string, error) {
	if override := os.Getenv("I18NCTL_CONFIG_DIR"); override != "" {
		return override, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("could not resolve the home directory: %w", err)
	}
	return filepath.Join(home, defaultConfigDirName), nil
}

// configStore loads and saves the named-profile configuration under one
// config directory with enforced permissions.
type configStore struct {
	dir string
}

func newConfigStore(dir string) *configStore {
	return &configStore{dir: dir}
}

// load reads the config file. A missing file yields an empty configuration
// (no profiles, no current profile), not an error. A present-but-unreadable or
// corrupt file is a client-internal failure (round-2 config-load fix): it is
// not a usage error, so it is classified CodeLocalInternalError (exit 1)
// here at the source so every caller — resolveProfile, buildClient, the
// profile commands — reports it consistently instead of misclassifying it as
// exit 2.
func (s *configStore) load() (*configFile, error) {
	path := filepath.Join(s.dir, configFileName)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &configFile{SchemaVersion: 1, Profiles: map[string]Profile{}}, nil
	}
	if err != nil {
		// Round-3 UX minor (b): name the file and offer a remedy so the user
		// can act on the failure instead of decoding a bare "internal error".
		return nil, client.NewLocalError(client.CodeLocalInternalError,
			fmt.Sprintf("could not read the config file at %s; fix its permissions or remove it", path), err)
	}
	var config configFile
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, client.NewLocalError(client.CodeLocalInternalError,
			fmt.Sprintf("the config file at %s is not valid JSON; fix it or remove it to start fresh", path), err)
	}
	if config.SchemaVersion != 1 {
		return nil, client.NewLocalError(client.CodeLocalInternalError,
			fmt.Sprintf("the config file at %s uses unsupported schemaVersion %d; remove it to start fresh", path, config.SchemaVersion), nil)
	}
	if config.Profiles == nil {
		config.Profiles = map[string]Profile{}
	}
	return &config, nil
}

// save writes the config file atomically with 0600 permissions inside a 0700
// directory. Failures are client-internal (round-2 config-load fix), not usage
// errors.
func (s *configStore) save(config *configFile) error {
	if err := os.MkdirAll(s.dir, configDirMode); err != nil {
		return client.NewLocalError(client.CodeLocalInternalError, "could not create the config directory", err)
	}
	if err := os.Chmod(s.dir, configDirMode); err != nil {
		return client.NewLocalError(client.CodeLocalInternalError, "could not set config directory permissions", err)
	}
	config.SchemaVersion = 1
	raw, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return client.NewLocalError(client.CodeLocalInternalError, "could not encode the config file", err)
	}
	if err := writeFileAtomic(filepath.Join(s.dir, configFileName), raw, configFileMode); err != nil {
		return client.NewLocalError(client.CodeLocalInternalError, "could not write the config file", err)
	}
	return nil
}

// writeFileAtomic writes one file atomically (temporary file + rename) with
// the exact requested permissions, so a credential file is never observable
// with looser permissions than intended.
func writeFileAtomic(path string, content []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, configDirMode); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return err
	}
	if _, err := temporary.Write(content); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryName, path)
}

// saveProfile inserts or replaces one profile's non-secret metadata and
// persists the config file. An invalid profile name is a usage error; config
// I/O failures are client-internal (classified by load/save).
func (s *configStore) saveProfile(profile Profile) error {
	if err := ValidateProfileName(profile.Name); err != nil {
		return usageError(err)
	}
	config, err := s.load()
	if err != nil {
		return err
	}
	config.Profiles[profile.Name] = profile
	if config.Current == "" {
		config.Current = profile.Name
	}
	return s.save(config)
}

// setCurrent selects the current profile. The profile must already exist; a
// nonexistent profile is a usage error, config I/O failures are internal.
func (s *configStore) setCurrent(name string) error {
	config, err := s.load()
	if err != nil {
		return err
	}
	if _, exists := config.Profiles[name]; !exists {
		return usageError(fmt.Errorf("profile %q does not exist", name))
	}
	config.Current = name
	return s.save(config)
}

// removeProfile deletes one profile's metadata. A nonexistent profile is a
// usage error (UX minor 2: consistent with setCurrent), so a typo is surfaced
// rather than silently ignored; config I/O failures are internal.
func (s *configStore) removeProfile(name string) error {
	config, err := s.load()
	if err != nil {
		return err
	}
	if _, exists := config.Profiles[name]; !exists {
		return usageError(fmt.Errorf("profile %q does not exist", name))
	}
	delete(config.Profiles, name)
	if config.Current == name {
		config.Current = ""
	}
	return s.save(config)
}

// resolveProfile resolves the effective profile for one command invocation:
// the --profile flag / I18N_PROFILE environment variable when set, otherwise
// the config file's current profile, otherwise the built-in "default"
// profile. It also applies the --server / I18N_SERVER override.
func (s *configStore) resolveProfile(flagProfile, flagServer string) (*Profile, error) {
	config, err := s.load()
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(flagProfile)
	if name == "" {
		name = strings.TrimSpace(os.Getenv("I18N_PROFILE"))
	}
	if name == "" {
		name = config.Current
	}
	if name == "" {
		name = "default"
	}
	if err := ValidateProfileName(name); err != nil {
		return nil, usageError(err)
	}
	profile, exists := config.Profiles[name]
	if !exists {
		// An unknown profile is not an error by itself: the environment
		// variable / flag path can still supply a complete ephemeral
		// configuration (server URL plus I18N_API_KEY).
		profile = Profile{Name: name}
	}
	if server := strings.TrimSpace(flagServer); server != "" {
		profile.ServerURL = server
	} else if envServer := strings.TrimSpace(os.Getenv("I18N_SERVER")); envServer != "" {
		profile.ServerURL = envServer
	}
	// An environment-carried API key selects the environment storage backend
	// for ephemeral use when the profile has no stored credential.
	if profile.AuthMethod == "" && os.Getenv("I18N_API_KEY") != "" {
		profile.AuthMethod = AuthMethodAPIKey
		profile.StorageBackend = StorageBackendEnvironment
		profile.EnvVar = "I18N_API_KEY"
	}
	return &profile, nil
}
