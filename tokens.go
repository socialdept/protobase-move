package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// tokensPath is where connect keeps each server's token, readable by this
// user only. Under $XDG_CONFIG_HOME when set, ~/.config otherwise.
func tokensPath() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "protobase-move", "tokens.json"), nil
}

func readTokens() map[string]string {
	tokens := map[string]string{}
	path, err := tokensPath()
	if err != nil {
		return tokens
	}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &tokens)
	}
	return tokens
}

func savedToken(hostname string) string {
	return readTokens()[hostname]
}

// saveToken keeps the token for the server, replacing an older one.
func saveToken(hostname, token string) error {
	path, err := tokensPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tokens := readTokens()
	tokens[hostname] = token
	raw, err := json.MarshalIndent(tokens, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
