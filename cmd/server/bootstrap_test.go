package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sempeters/i18n/internal/identity"
	"github.com/sempeters/i18n/internal/storage/contract"
	"github.com/sempeters/i18n/internal/storage/sqlite"
)

// TestBootstrapOptionsValidate covers the flag-combination rules (round-1
// Tests M2): the three operations are mutually exclusive, create requires
// exactly one credential kind, and recover takes only --email.
func TestBootstrapOptionsValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		opts    bootstrapOptions
		wantErr string // substring; empty means the combination is valid
	}{
		{"no flags", bootstrapOptions{}, "requires one operation"},
		{"email only", bootstrapOptions{email: "admin@example.test"}, "requires --display-name"},
		{"display name only", bootstrapOptions{displayName: "Admin"}, "requires --email"},
		{"password file only", bootstrapOptions{passwordFile: "/x"}, "requires --email"},
		{"create without credential", bootstrapOptions{email: "a@b.c", displayName: "A"}, "exactly one of"},
		{"local admin valid", bootstrapOptions{email: "a@b.c", displayName: "A", passwordFile: "/x"}, ""},
		{"oidc issuer only", bootstrapOptions{email: "a@b.c", displayName: "A", oidcIssuer: "https://issuer.example"}, "requires both"},
		{"oidc subject only", bootstrapOptions{email: "a@b.c", displayName: "A", oidcSubject: "sub"}, "requires both"},
		{"oidc admin valid", bootstrapOptions{email: "a@b.c", displayName: "A", oidcIssuer: "https://issuer.example", oidcSubject: "sub"}, ""},
		{"local and oidc together", bootstrapOptions{email: "a@b.c", displayName: "A", passwordFile: "/x", oidcIssuer: "https://issuer.example", oidcSubject: "sub"}, "exactly one of"},
		{"recover without email", bootstrapOptions{recover: true}, "--recover requires --email"},
		{"recover valid", bootstrapOptions{recover: true, email: "a@b.c"}, ""},
		{"recover with display name", bootstrapOptions{recover: true, email: "a@b.c", displayName: "A"}, "mutually exclusive"},
		{"recover with password file", bootstrapOptions{recover: true, email: "a@b.c", passwordFile: "/x"}, "mutually exclusive"},
		{"recover with oidc", bootstrapOptions{recover: true, email: "a@b.c", oidcIssuer: "i", oidcSubject: "s"}, "mutually exclusive"},
		{"consume valid", bootstrapOptions{consumeRecoveryFile: "/x"}, ""},
		{"consume with email", bootstrapOptions{consumeRecoveryFile: "/x", email: "a@b.c"}, "mutually exclusive"},
		{"consume with recover", bootstrapOptions{consumeRecoveryFile: "/x", recover: true}, "mutually exclusive"},
		{"consume with display name", bootstrapOptions{consumeRecoveryFile: "/x", displayName: "A"}, "mutually exclusive"},
		{"consume with password file", bootstrapOptions{consumeRecoveryFile: "/x", passwordFile: "/y"}, "mutually exclusive"},
		{"consume with oidc", bootstrapOptions{consumeRecoveryFile: "/x", oidcIssuer: "i", oidcSubject: "s"}, "mutually exclusive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.opts.validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validate() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

// writeSecretFile writes a mode-exact file for the secret-file tests.
// os.WriteFile applies the mode only at creation, so Chmod pins it.
func writeSecretFile(t *testing.T, path string, mode os.FileMode, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

// TestReadSecretValueFile covers the ADR-0003 secret-file rules (round-1
// Tests M2): regular file, not a symlink, mode 0600 or stricter, 64 KiB cap,
// no NUL bytes, and exactly one trailing line ending removed.
func TestReadSecretValueFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	posix := runtime.GOOS != "windows"

	t.Run("valid values", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			content string
			want    string
		}{
			{"no trailing newline", "s3cret", "s3cret"},
			{"trailing LF stripped", "s3cret\n", "s3cret"},
			{"trailing CRLF stripped", "s3cret\r\n", "s3cret"},
			{"trailing CR stripped", "s3cret\r", "s3cret"},
			{"only one line ending stripped", "s3cret\n\n", "s3cret\n"},
			{"empty file", "", ""},
		}
		for _, tc := range cases {
			path := filepath.Join(dir, "valid-"+tc.name+".txt")
			writeSecretFile(t, path, 0o600, []byte(tc.content))
			got, err := readSecretValueFile(path, "test secret")
			if err != nil {
				t.Errorf("%s: readSecretValueFile = %v, want nil", tc.name, err)
				continue
			}
			if got != tc.want {
				t.Errorf("%s: readSecretValueFile = %q, want %q", tc.name, got, tc.want)
			}
		}
	})

	t.Run("stricter mode accepted", func(t *testing.T) {
		if !posix {
			t.Skip("mode rules are POSIX-only")
		}
		t.Parallel()
		path := filepath.Join(dir, "strict.txt")
		writeSecretFile(t, path, 0o400, []byte("s3cret\n"))
		if _, err := readSecretValueFile(path, "test secret"); err != nil {
			t.Fatalf("mode 0400 must be accepted (0600 or stricter): %v", err)
		}
	})

	t.Run("rejects", func(t *testing.T) {
		t.Parallel()
		tooLarge := make([]byte, 64*1024+1)
		exactLimit := make([]byte, 64*1024)
		for i := range tooLarge {
			tooLarge[i] = 'a'
		}
		for i := range exactLimit {
			exactLimit[i] = 'a'
		}
		cases := []struct {
			name    string
			path    string
			wantErr string
		}{
			{"missing file", filepath.Join(dir, "does-not-exist.txt"), "cannot stat"},
		}
		for _, tc := range cases {
			if _, err := readSecretValueFile(tc.path, "test secret"); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: error = %v, want containing %q", tc.name, err, tc.wantErr)
			}
		}

		bigPath := filepath.Join(dir, "too-large.txt")
		writeSecretFile(t, bigPath, 0o600, tooLarge)
		if _, err := readSecretValueFile(bigPath, "test secret"); err == nil || !strings.Contains(err.Error(), "64 KiB") {
			t.Errorf("too large: error = %v, want 64 KiB limit", err)
		}

		exactPath := filepath.Join(dir, "exact-limit.txt")
		writeSecretFile(t, exactPath, 0o600, exactLimit)
		if _, err := readSecretValueFile(exactPath, "test secret"); err != nil {
			t.Errorf("exactly 64 KiB must be accepted: %v", err)
		}

		nulPath := filepath.Join(dir, "nul.txt")
		writeSecretFile(t, nulPath, 0o600, []byte("abc\x00def"))
		if _, err := readSecretValueFile(nulPath, "test secret"); err == nil || !strings.Contains(err.Error(), "NUL") {
			t.Errorf("NUL byte: error = %v, want NUL rejection", err)
		}

		dirPath := filepath.Join(dir, "a-directory")
		if err := os.Mkdir(dirPath, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if _, err := readSecretValueFile(dirPath, "test secret"); err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Errorf("directory: error = %v, want regular-file rejection", err)
		}

		if posix {
			loosePath := filepath.Join(dir, "loose.txt")
			writeSecretFile(t, loosePath, 0o644, []byte("s3cret"))
			if _, err := readSecretValueFile(loosePath, "test secret"); err == nil || !strings.Contains(err.Error(), "0600 or stricter") {
				t.Errorf("mode 0644: error = %v, want mode rejection", err)
			}

			groupPath := filepath.Join(dir, "group.txt")
			writeSecretFile(t, groupPath, 0o640, []byte("s3cret"))
			if _, err := readSecretValueFile(groupPath, "test secret"); err == nil || !strings.Contains(err.Error(), "0600 or stricter") {
				t.Errorf("mode 0640: error = %v, want mode rejection", err)
			}

			targetPath := filepath.Join(dir, "target.txt")
			writeSecretFile(t, targetPath, 0o600, []byte("s3cret"))
			linkPath := filepath.Join(dir, "link.txt")
			if err := os.Symlink(targetPath, linkPath); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			if _, err := readSecretValueFile(linkPath, "test secret"); err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Errorf("symlink: error = %v, want symlink rejection", err)
			}
		}
	})
}

// TestReadKEKFile covers the KEK file rules (round-1 Tests M2): 64 lowercase
// hex characters encoding the 32-byte AES-256 key, one optional trailing line
// ending, and the ADR-0003 file protections.
func TestReadKEKFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	posix := runtime.GOOS != "windows"
	validHex := strings.Repeat("0123456789abcdef", 4)

	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			content string
		}{
			{"plain", validHex},
			{"trailing LF", validHex + "\n"},
			{"trailing CRLF", validHex + "\r\n"},
		}
		for _, tc := range cases {
			path := filepath.Join(dir, "kek-"+tc.name+".txt")
			writeSecretFile(t, path, 0o600, []byte(tc.content))
			kek, err := readKEKFile(path)
			if err != nil {
				t.Errorf("%s: readKEKFile = %v, want nil", tc.name, err)
				continue
			}
			if len(kek) != 32 {
				t.Errorf("%s: KEK length = %d, want 32", tc.name, len(kek))
			}
			if kek[0] != 0x01 || kek[1] != 0x23 {
				t.Errorf("%s: KEK bytes = %x, want decode of %q", tc.name, kek[:2], validHex[:4])
			}
		}
	})

	t.Run("rejects", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			content string
			wantErr string
		}{
			{"empty", "", "exactly 64"},
			{"too short", validHex[:63], "exactly 64"},
			{"too long", validHex + "ab", "exactly 64"},
			{"uppercase", strings.ToUpper(validHex), "lowercase"},
			{"non hex", strings.Repeat("z", 64), "not valid lowercase hexadecimal"},
		}
		for _, tc := range cases {
			path := filepath.Join(dir, "bad-kek-"+tc.name+".txt")
			writeSecretFile(t, path, 0o600, []byte(tc.content))
			if _, err := readKEKFile(path); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: error = %v, want containing %q", tc.name, err, tc.wantErr)
			}
		}

		if _, err := readKEKFile(filepath.Join(dir, "missing-kek.txt")); err == nil || !strings.Contains(err.Error(), "cannot stat") {
			t.Errorf("missing file: error = %v, want cannot stat", err)
		}

		if posix {
			loosePath := filepath.Join(dir, "loose-kek.txt")
			writeSecretFile(t, loosePath, 0o644, []byte(validHex))
			if _, err := readKEKFile(loosePath); err == nil || !strings.Contains(err.Error(), "0600 or stricter") {
				t.Errorf("mode 0644: error = %v, want mode rejection", err)
			}

			targetPath := filepath.Join(dir, "kek-target.txt")
			writeSecretFile(t, targetPath, 0o600, []byte(validHex))
			linkPath := filepath.Join(dir, "kek-link.txt")
			if err := os.Symlink(targetPath, linkPath); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			if _, err := readKEKFile(linkPath); err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Errorf("symlink: error = %v, want symlink rejection", err)
			}
		}
	})
}

// TestRunBootstrapHelpExitsClean proves --help is not a failure (round-1 UX
// M2): the usage text goes to stderr and the command returns nil so the
// process exits 0 instead of logging an ERROR and exiting 1.
func TestRunBootstrapHelpExitsClean(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--help"}, {"-h"}} {
		var stdout, stderr bytes.Buffer
		if err := runBootstrap(context.Background(), args, &stdout, &stderr); err != nil {
			t.Errorf("runBootstrap(%v) = %v, want nil", args, err)
		}
		if !strings.Contains(stderr.String(), "Usage") {
			t.Errorf("runBootstrap(%v): stderr missing usage text; got %q", args, stderr.String())
		}
		if stdout.Len() != 0 {
			t.Errorf("runBootstrap(%v): stdout = %q, want empty (stdout carries only the credential)", args, stdout.String())
		}
	}
}

// TestRunBootstrapRejectsBadInvocations proves flag-parsing and validation
// failures happen before any database work: the errors are the parse /
// validation errors, not configuration or database errors, even though the
// injected environment points at a database that cannot be opened.
func TestRunBootstrapRejectsBadInvocations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	bogus := hermeticLoadOptions("I18N_DATABASE__PATH=" + filepath.Join(t.TempDir(), "nonexistent-dir", "i18n.db"))
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"unknown flag", []string{"--nope"}, "parse bootstrap flags"},
		{"positional argument", []string{"extra"}, "accepts no positional arguments"},
		{"invalid combination", []string{"--email", "a@b.c"}, "requires --display-name"},
		{"no operation", []string{}, "requires one operation"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			err := runBootstrapWithOptions(ctx, tc.args, &stdout, &stderr, &bogus)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("runBootstrap(%v) = %v, want error containing %q", tc.args, err, tc.wantErr)
			}
		})
	}
}

// TestRunBootstrapEndToEnd drives the real offline command against a fresh
// SQLite database (round-1 Tests M2): local administrator bootstrap, the
// one-time guard, recovery credential rotation, one-time consumption with
// state-specific errors, and the durable identity/audit rows each step
// commits.
func TestRunBootstrapEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("secret-file mode rules are POSIX-only")
	}
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "i18n.db")
	loadOpts := hermeticLoadOptions("I18N_DATABASE__PATH=" + dbPath)

	passwordPath := filepath.Join(dir, "password.txt")
	writeSecretFile(t, passwordPath, 0o600, []byte("correct-horse-42\n"))

	run := func(args ...string) (string, error) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		err := runBootstrapWithOptions(ctx, args, &stdout, &stderr, &loadOpts)
		return strings.TrimSpace(stdout.String()), err
	}

	// 1. Bootstrap the local administrator: stdout carries exactly the
	// one-time recovery credential.
	credentialA, err := run("--email", "admin@example.test", "--display-name", "Instance Admin", "--password-file", passwordPath)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if !strings.HasPrefix(credentialA, identity.BootstrapCredentialPrefix) {
		t.Fatalf("bootstrap stdout = %q, want a %q-prefixed credential", credentialA, identity.BootstrapCredentialPrefix)
	}

	// The durable rows: instance-administrator marker, bootstrap_state
	// singleton, and the atomic bootstrap audit event.
	assertSQLite := func(query string, want int64, args ...any) {
		t.Helper()
		handle, err := sqlite.Open(ctx, contract.Config{Backend: contract.BackendSQLite, DSN: dbPath})
		if err != nil {
			t.Fatalf("open sqlite for assertion: %v", err)
		}
		defer func() { _ = handle.Close() }()
		var got int64
		if err := handle.DB.QueryRowContext(ctx, query, args...).Scan(&got); err != nil {
			t.Fatalf("assertion query %q: %v", query, err)
		}
		if got != want {
			t.Errorf("query %q = %d, want %d", query, got, want)
		}
	}
	assertSQLite("SELECT is_instance_administrator FROM users WHERE email = ?", 1, "admin@example.test")
	assertSQLite("SELECT COUNT(*) FROM bootstrap_state WHERE id = 1", 1)
	assertSQLite("SELECT COUNT(*) FROM audit_events WHERE action = 'identity.bootstrap.completed'", 1)

	// 2. A second bootstrap fails on the one-time guard.
	if _, err := run("--email", "second@example.test", "--display-name", "Second", "--password-file", passwordPath); err == nil ||
		!strings.Contains(err.Error(), "bootstrap already completed") {
		t.Fatalf("second bootstrap error = %v, want bootstrap-already-completed", err)
	}

	// 3. --recover rotates the credential: A moves to rotated, B is issued.
	credentialB, err := run("--recover", "--email", "admin@example.test")
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if !strings.HasPrefix(credentialB, identity.BootstrapCredentialPrefix) || credentialB == credentialA {
		t.Fatalf("recover stdout = %q, want a fresh credential distinct from %q", credentialB, credentialA)
	}

	// 4. Consuming the rotated credential A fails with the specific rotated
	// error (not the generic not-issued one).
	credFileA := filepath.Join(dir, "credential-a.txt")
	writeSecretFile(t, credFileA, 0o600, []byte(credentialA+"\n"))
	if _, err := run("--consume-recovery-file", credFileA); err == nil ||
		!strings.Contains(err.Error(), "rotated") {
		t.Fatalf("consume rotated error = %v, want the rotated-specific error", err)
	}

	// 5. Consuming the issued credential B succeeds: sessions are revoked,
	// state rotates, and the replacement credential C is printed once.
	credFileB := filepath.Join(dir, "credential-b.txt")
	writeSecretFile(t, credFileB, 0o600, []byte(credentialB+"\n"))
	credentialC, err := run("--consume-recovery-file", credFileB)
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	if !strings.HasPrefix(credentialC, identity.BootstrapCredentialPrefix) || credentialC == credentialB {
		t.Fatalf("consume stdout = %q, want a fresh replacement credential", credentialC)
	}
	assertSQLite("SELECT COUNT(*) FROM audit_events WHERE action = 'identity.bootstrap.recovery_rotated'", 2)

	// 6. Re-consuming B fails with the specific consumed error: one-time use.
	if _, err := run("--consume-recovery-file", credFileB); err == nil ||
		!strings.Contains(err.Error(), "already consumed") {
		t.Fatalf("re-consume error = %v, want the consumed-specific error", err)
	}

	// 7. An unknown credential fails with not-found.
	bogusFile := filepath.Join(dir, "credential-bogus.txt")
	writeSecretFile(t, bogusFile, 0o600, []byte(identity.BootstrapCredentialPrefix+"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n"))
	if _, err := run("--consume-recovery-file", bogusFile); err == nil ||
		!errors.Is(err, identity.ErrRecoveryCredentialNotFound) && !strings.Contains(err.Error(), "not found") {
		t.Fatalf("consume unknown error = %v, want not-found", err)
	}
}
