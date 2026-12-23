package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sempeters/i18n/api/client"
)

// Protected token storage for i18nctl (P2-011, requirements CLT-005,
// SEC-001). Secrets are accepted through environment variables or protected
// files — never required command-line arguments (CLT-004) — and are written
// only to a 0600 file inside the 0700 token directory (CLT-005: "OS keyring
// or 0600 storage"). Stable command output carries only secretRedacted:
// true metadata; raw secrets are never printed, logged, or included in
// error messages (ADR-0021 section 3.2).

// tokenFile is the on-disk per-profile secret material. AccessToken and
// RefreshToken are empty for API-key profiles; APIKey is empty for
// token-family profiles.
type tokenFile struct {
	SchemaVersion      int        `json:"schemaVersion"`
	ProfileName        string     `json:"profileName"`
	AuthMethod         AuthMethod `json:"authMethod"`
	APIKey             string     `json:"apiKey,omitempty"`
	AccessToken        string     `json:"accessToken,omitempty"`
	RefreshToken       string     `json:"refreshToken,omitempty"`
	AccessTokenExpiry  *time.Time `json:"accessTokenExpiresAt,omitempty"`
	RefreshTokenExpiry *time.Time `json:"refreshTokenExpiresAt,omitempty"`
}

// tokenStore reads and writes per-profile secret files under the config
// directory's token subdirectory.
type tokenStore struct {
	dir string
}

func newTokenStore(configDir string) *tokenStore {
	return &tokenStore{dir: filepath.Join(configDir, tokensDirName)}
}

func (s *tokenStore) path(profileName string) string {
	return filepath.Join(s.dir, profileName+".json")
}

// load reads one profile's token file. A missing file yields (nil, nil): the
// profile has no stored credential. All failures are client-internal (round-3
// Tests minor 4: classified at the source, matching configStore), so every
// caller reports them consistently instead of misclassifying them as usage
// errors.
//
// UX minor 10: the on-read permission is verified — a token file that is
// readable by anyone other than the owner (mode & 0o077 != 0) is refused
// rather than silently trusted, so a permission regression introduced outside
// the CLI cannot leak a credential into a process that reads it.
func (s *tokenStore) load(profileName string) (*tokenFile, error) {
	path := s.path(profileName)
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, client.NewLocalError(client.CodeLocalInternalError, fmt.Sprintf("could not stat the token file for profile %q", profileName), err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, client.NewLocalError(client.CodeLocalInternalError, fmt.Sprintf("the token file for profile %q has insecure permissions %04o (want 0600); refusing to read it", profileName, info.Mode().Perm()), nil)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, client.NewLocalError(client.CodeLocalInternalError, fmt.Sprintf("could not read the token file for profile %q", profileName), err)
	}
	var tokens tokenFile
	if err := json.Unmarshal(raw, &tokens); err != nil {
		return nil, client.NewLocalError(client.CodeLocalInternalError, fmt.Sprintf("the token file for profile %q is not valid JSON", profileName), err)
	}
	if tokens.SchemaVersion != 1 {
		return nil, client.NewLocalError(client.CodeLocalInternalError, fmt.Sprintf("unsupported token schemaVersion %d for profile %q", tokens.SchemaVersion, profileName), nil)
	}
	return &tokens, nil
}

// save writes one profile's token file atomically with 0600 permissions
// inside the 0700 token directory. An invalid profile name is a usage error;
// I/O failures are client-internal (classified at the source).
func (s *tokenStore) save(tokens *tokenFile) error {
	if err := ValidateProfileName(tokens.ProfileName); err != nil {
		return usageError(err)
	}
	if err := os.MkdirAll(s.dir, configDirMode); err != nil {
		return client.NewLocalError(client.CodeLocalInternalError, "could not create the token directory", err)
	}
	if err := os.Chmod(s.dir, configDirMode); err != nil {
		return client.NewLocalError(client.CodeLocalInternalError, "could not set token directory permissions", err)
	}
	tokens.SchemaVersion = 1
	raw, err := json.MarshalIndent(tokens, "", "  ")
	if err != nil {
		return client.NewLocalError(client.CodeLocalInternalError, "could not encode the token file", err)
	}
	if err := writeFileAtomic(s.path(tokens.ProfileName), raw, configFileMode); err != nil {
		return client.NewLocalError(client.CodeLocalInternalError, "could not write the token file", err)
	}
	return nil
}

// erase removes one profile's token file. A missing file is not an error
// (a repeated local logout after logged-out is a local no-op, ADR-0021
// section 5.4). Other failures are client-internal (classified at the source).
func (s *tokenStore) erase(profileName string) error {
	err := os.Remove(s.path(profileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return client.NewLocalError(client.CodeLocalInternalError, fmt.Sprintf("could not erase the token file for profile %q", profileName), err)
	}
	return nil
}

// resolveCredential resolves the effective bearer credential for one profile
// and reports the storage backend it was actually resolved from.
//
// The backend report keeps status output honest (UX minor 12): a credential
// that came from the environment fallback is reported as "environment", never
// as the profile's configured file-0600 backend.
//
// The returned secret must never be logged, printed, or embedded in error
// messages.
func (s *tokenStore) resolveCredential(profile *Profile) (credential string, backend StorageBackend, err error) {
	if profile.StorageBackend == StorageBackendEnvironment {
		envVar := profile.EnvVar
		if envVar == "" {
			envVar = "I18N_API_KEY"
		}
		return strings.TrimSpace(os.Getenv(envVar)), StorageBackendEnvironment, nil
	}
	tokens, err := s.load(profile.Name)
	if err != nil {
		return "", "", err
	}
	if tokens != nil {
		switch tokens.AuthMethod {
		case AuthMethodAPIKey:
			return tokens.APIKey, StorageBackendFile0600, nil
		case AuthMethodLocal, AuthMethodOIDCDevice:
			return tokens.AccessToken, StorageBackendFile0600, nil
		default:
			return "", StorageBackendFile0600, nil
		}
	}
	// No stored credential: fall back to the well-known environment variable
	// for ephemeral use. Report the environment backend ONLY when the variable
	// actually holds a credential; when it is unset there is no credential and
	// no backend to report, so a fresh-install status must not dishonestly claim
	// storageBackend:"environment" (round-3 UX minor). The empty backend is
	// omitted from the output document (omitempty).
	if envCredential := strings.TrimSpace(os.Getenv("I18N_API_KEY")); envCredential != "" {
		return envCredential, StorageBackendEnvironment, nil
	}
	return "", "", nil
}
