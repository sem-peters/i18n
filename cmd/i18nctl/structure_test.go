package main

import (
	"strings"
	"testing"
)

// TestStructureCommandsRegistered proves the P7-007 administration command
// tree is mounted on the root command with its subcommands.
func TestStructureCommandsRegistered(t *testing.T) {
	deps, _, _ := testDeps(t)
	stdout, _, err := executeCommand(deps, []string{})
	if err != nil {
		t.Fatalf("root help returned an error: %v", err)
	}
	for _, expected := range []string{"app", "env", "lang", "ns"} {
		if !strings.Contains(stdout, expected) {
			t.Errorf("root help %q does not list the %q command", stdout, expected)
		}
	}

	for _, args := range [][]string{
		{"app", "--help"},
		{"env", "--help"},
		{"lang", "--help"},
		{"ns", "--help"},
	} {
		stdout, _, err := executeCommand(deps, args)
		if err != nil {
			t.Fatalf("%v help returned an error: %v", args, err)
		}
		if !strings.Contains(stdout, "Usage:") {
			t.Errorf("%v help output %q lacks Usage", args, stdout)
		}
	}
}

// TestStructureCommandSubcommands prove each administration group exposes
// its planned subcommands.
func TestStructureCommandSubcommands(t *testing.T) {
	deps, _, _ := testDeps(t)
	cases := []struct {
		group string
		subs  []string
	}{
		{"app", []string{"create", "list", "get", "update"}},
		{"env", []string{"list", "create", "get", "update", "reorder"}},
		{"lang", []string{"list", "add", "reorder", "source"}},
		{"ns", []string{"list", "create", "get", "update"}},
	}
	for _, tc := range cases {
		stdout, _, err := executeCommand(deps, []string{tc.group, "--help"})
		if err != nil {
			t.Fatalf("%s help: %v", tc.group, err)
		}
		for _, sub := range tc.subs {
			if !strings.Contains(stdout, sub) {
				t.Errorf("%s help %q does not list subcommand %q", tc.group, stdout, sub)
			}
		}
	}
}

// TestStructureCommandsValidateFlags proves the administration commands
// reject missing required flags and invalid slugs as usage errors (exit 2)
// before any network call.
func TestStructureCommandsValidateFlags(t *testing.T) {
	cases := [][]string{
		{"app", "create", "--slug", "shop"}, // missing --name/--source-locale/--languages
		{"app", "create", "--slug", "bad slug!", "--name", "N", "--source-locale", "en", "--languages", "en"}, // invalid slug
		{"app", "get"},                                      // missing --app
		{"app", "update", "--app", "shop"},                  // missing --name
		{"env", "create", "--app", "shop", "--env", "prod"}, // missing --name
		{"env", "reorder", "--app", "shop"},                 // missing --envs
		{"lang", "add", "--app", "shop"},                    // missing --locale
		{"lang", "reorder", "--app", "shop"},                // missing --locales
		{"lang", "source", "--app", "shop"},                 // missing --locale
		{"ns", "create", "--app", "shop", "--ns", "ui"},     // missing --name
		{"ns", "get", "--app", "shop"},                      // missing --ns
		{"ns", "update", "--app", "shop", "--ns", "ui"},     // missing --name
	}
	for _, args := range cases {
		deps, _, _ := testDeps(t)
		_, _, code := executeWithExitCode(deps, args)
		if code != 2 {
			t.Errorf("%v exit code = %d, want 2 (usage)", args, code)
		}
	}
}
