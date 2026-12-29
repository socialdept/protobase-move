package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConnectSavesOneTokenPerServerForThisUserOnly(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PROTOBASE_MOVE_TOKEN", "")

	saveToken("pds.example.com", "pbmv_old")
	saveToken("other.example.com", "pbmv_other")
	saveToken("pds.example.com", "pbmv_new")

	opts := &options{}
	if token, err := opts.token("", "pds.example.com"); err != nil || token != "pbmv_new" {
		t.Fatalf("token %q, err %v", token, err)
	}
	if _, err := opts.token("", "unknown.example.com"); err == nil {
		t.Fatal("found a token for a server that never connected")
	}
	path, _ := tokensPath()
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%s: %v %v", filepath.Base(path), info.Mode(), err)
	}
}

func TestConnectReadsTheTokenFromInput(t *testing.T) {
	var prompt strings.Builder
	token, err := readToken(strings.NewReader("  pbmv_abc  \n"), &prompt, true)
	if err != nil || token != "pbmv_abc" || !strings.Contains(prompt.String(), "Paste the token") {
		t.Fatalf("token %q, err %v, prompt %q", token, err, prompt.String())
	}

	prompt.Reset()
	if token, err := readToken(strings.NewReader("pbmv_piped"), &prompt, false); err != nil || token != "pbmv_piped" || prompt.Len() != 0 {
		t.Fatalf("piped: token %q, err %v, prompt %q", token, err, prompt.String())
	}

	if _, err := readToken(strings.NewReader("\n"), &prompt, false); err == nil {
		t.Fatal("took an empty token")
	}
}
