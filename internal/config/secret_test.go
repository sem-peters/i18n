package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestReadSecretFileTrailingNewlineHandling_ARC005(t *testing.T) {
	cases := []struct {
		name     string
		contents string
		want     string
	}{
		{"no trailing newline", "secret", "secret"},
		{"trailing LF", "secret\n", "secret"},
		{"trailing CRLF", "secret\r\n", "secret"},
		{"one LF only is removed", "secret\n\n", "secret\n"},
		{"trailing CR without LF is kept", "secret\r", "secret\r"},
		{"empty file", "", ""},
		{"multi-line content", "line1\nline2\n", "line1\nline2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSecretFile(t, "secret", tc.contents)
			got, err := readSecretFile("test.key", path)
			if err != nil {
				t.Fatalf("readSecretFile: %v", err)
			}
			if got != tc.want {
				t.Fatalf("content = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReadSecretFilePermissions_ARC005(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not apply on windows")
	}
	cases := []struct {
		mode    os.FileMode
		wantErr bool
	}{
		{0o600, false},
		{0o400, false},
		{0o644, true},
		{0o640, true},
		{0o604, true},
		{0o660, true},
		{0o700, true}, // owner execute is beyond 0600
		{0o666, true},
	}
	for _, tc := range cases {
		t.Run(tc.mode.String(), func(t *testing.T) {
			path := writeSecretFile(t, "secret", "value")
			if err := os.Chmod(path, tc.mode); err != nil {
				t.Fatalf("chmod: %v", err)
			}
			_, err := readSecretFile("test.key", path)
			if tc.wantErr {
				configErr := requireErrorCode(t, err, CodeSecretFile)
				if !strings.Contains(configErr.Error(), "0600 or stricter") {
					t.Fatalf("error = %v, want a permissions message", configErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("mode %04o rejected: %v", tc.mode, err)
			}
		})
	}
}

func TestReadSecretFileUnreadableFile_ARC005(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not apply on windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can read files regardless of permission bits")
	}
	// Modes stricter than 0600 pass the permission check but an unreadable
	// file is still a startup error, reported without echoing contents.
	path := writeSecretFile(t, "secret", "value")
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	_, err := readSecretFile("test.key", path)
	requireErrorCode(t, err, CodeSecretFile)
}

func TestReadSecretFileRejectsSymlink_ARC005(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires additional privileges on windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	_, err := readSecretFile("test.key", link)
	configErr := requireErrorCode(t, err, CodeSecretFile)
	if !strings.Contains(configErr.Error(), "symlink") {
		t.Fatalf("error = %v, want a symlink message", configErr)
	}
}

func TestReadSecretFileRejectsNonRegularFile_ARC005(t *testing.T) {
	_, err := readSecretFile("test.key", t.TempDir())
	requireErrorCode(t, err, CodeSecretFile)
}

func TestReadSecretFileSizeLimit_ARC005(t *testing.T) {
	t.Run("exactly 64 KiB is accepted", func(t *testing.T) {
		path := writeSecretFile(t, "secret", strings.Repeat("a", maxSecretFileBytes))
		got, err := readSecretFile("test.key", path)
		if err != nil {
			t.Fatalf("readSecretFile: %v", err)
		}
		if len(got) != maxSecretFileBytes {
			t.Fatalf("len = %d, want %d", len(got), maxSecretFileBytes)
		}
	})

	t.Run("64 KiB plus one byte is rejected", func(t *testing.T) {
		path := writeSecretFile(t, "secret", strings.Repeat("a", maxSecretFileBytes+1))
		_, err := readSecretFile("test.key", path)
		requireErrorCode(t, err, CodeSecretFile)
	})
}

func TestReadSecretFileRejectsNUL_ARC005(t *testing.T) {
	path := writeSecretFile(t, "secret", "abc\x00def")
	_, err := readSecretFile("test.key", path)
	configErr := requireErrorCode(t, err, CodeSecretFile)
	if !strings.Contains(configErr.Error(), "NUL") {
		t.Fatalf("error = %v, want a NUL message", configErr)
	}
}

func TestReadSecretFileMissing_ARC005(t *testing.T) {
	_, err := readSecretFile("test.key", filepath.Join(t.TempDir(), "missing"))
	requireErrorCode(t, err, CodeSecretFile)
}

func TestSecretFileErrorsNeverEchoContents_ARC005(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not apply on windows")
	}
	const secret = "TOP-SECRET-VALUE-12345"
	path := writeSecretFile(t, "secret", secret)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	_, err := readSecretFile("test.key", path)
	configErr := requireErrorCode(t, err, CodeSecretFile)
	if strings.Contains(configErr.Error(), secret) {
		t.Fatalf("error leaked the file contents: %v", configErr)
	}
}

func TestDSNFromSecretFile_ARC005(t *testing.T) {
	dsnFile := writeSecretFile(t, "dsn", "postgresql://file:file-secret@db.example/i18n\n")
	cfg := mustLoad(t,
		"I18N_DATABASE__DRIVER=postgres",
		"I18N_DATABASE__DSN_FILE="+dsnFile,
	)
	if cfg.Database.DSN != "postgresql://file:file-secret@db.example/i18n" {
		t.Fatalf("DSN = %q, want the file content without the trailing LF", cfg.Database.DSN)
	}
	if cfg.Database.DSNFile != dsnFile {
		t.Fatalf("DSNFile = %q, want %q", cfg.Database.DSNFile, dsnFile)
	}
}

func TestGoogleCredentialsFromSecretFile_ARC005(t *testing.T) {
	credFile := writeSecretFile(t, "google.json", "{\"private_key\":\"file-secret\"}\n")
	cfg := mustLoad(t, "I18N_PROVIDER__GOOGLE__CREDENTIALS_FILE="+credFile)
	if cfg.Provider.Google.CredentialsJSON != `{"private_key":"file-secret"}` {
		t.Fatalf("CredentialsJSON = %q, want the file content", cfg.Provider.Google.CredentialsJSON)
	}
	if cfg.Provider.Google.CredentialsFile != credFile {
		t.Fatalf("CredentialsFile = %q, want %q", cfg.Provider.Google.CredentialsFile, credFile)
	}
}

// TestSecretFileFailuresThroughLoad_ReviewMinor5 exercises secret-file
// failures through the complete Load path (not just readSecretFile directly).
func TestSecretFileFailuresThroughLoad_ReviewMinor5(t *testing.T) {
	t.Run("bad permissions through Load", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX permission bits do not apply on windows")
		}
		dsnFile := writeSecretFile(t, "dsn", "postgresql://user:secret@db.example/i18n")
		if err := os.Chmod(dsnFile, 0o644); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		_, err := loadForTest(t,
			"I18N_DATABASE__DRIVER=postgres",
			"I18N_DATABASE__DSN_FILE="+dsnFile,
		)
		configErr := requireErrorCode(t, err, CodeSecretFile)
		if configErr.Key != "database.dsn" {
			t.Fatalf("error key = %q, want database.dsn", configErr.Key)
		}
		if strings.Contains(configErr.Error(), "secret@") {
			t.Fatalf("error leaked file contents: %v", configErr)
		}
	})

	t.Run("symlink through Load", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires additional privileges on windows")
		}
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, []byte("postgresql://user:secret@db.example/i18n"), 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		link := filepath.Join(dir, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		_, err := loadForTest(t,
			"I18N_DATABASE__DRIVER=postgres",
			"I18N_DATABASE__DSN_FILE="+link,
		)
		requireErrorCode(t, err, CodeSecretFile)
	})

	t.Run("missing file through Load", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_DATABASE__DRIVER=postgres",
			"I18N_DATABASE__DSN_FILE="+filepath.Join(t.TempDir(), "missing"),
		)
		requireErrorCode(t, err, CodeSecretFile)
	})

	t.Run("google credentials file failure through Load", func(t *testing.T) {
		_, err := loadForTest(t,
			"I18N_PROVIDER__GOOGLE__CREDENTIALS_FILE="+filepath.Join(t.TempDir(), "missing"),
		)
		configErr := requireErrorCode(t, err, CodeSecretFile)
		if configErr.Key != "provider.google.credentialsJson" {
			t.Fatalf("error key = %q, want provider.google.credentialsJson", configErr.Key)
		}
	})
}
