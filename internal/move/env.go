package move

import (
	"bufio"
	"strings"
)

// ParseEnv reads a dotenv file: KEY=VALUE lines, optionally quoted, with
// comments and blank lines skipped. The control plane reads it the same way.
func ParseEnv(contents string) map[string]string {
	env := map[string]string{}
	scanner := bufio.NewScanner(strings.NewReader(contents))
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		name, value, _ := strings.Cut(line, "=")
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		env[strings.TrimSpace(name)] = value
	}
	return env
}

// sealedKeys are the pds.env values Protobase reads at the import. Only these
// are sealed and sent, so mail and blob store credentials stay on this
// machine.
var sealedKeys = []string{
	"PDS_HOSTNAME",
	"PDS_JWT_SECRET",
	"PDS_ADMIN_PASSWORD",
	"PDS_PLC_ROTATION_KEY_K256_PRIVATE_KEY_HEX",
	"PDS_INVITE_REQUIRED",
	"PDS_BLOB_UPLOAD_LIMIT",
}

// SealableEnv is the part of pds.env sent to Protobase, as KEY=VALUE lines.
func SealableEnv(contents string) string { return sealable(ParseEnv(contents)) }

// sealable is the part of the PDS's configuration sent to Protobase.
func sealable(env map[string]string) string {
	var b strings.Builder
	for _, key := range sealedKeys {
		if value, ok := env[key]; ok {
			b.WriteString(key + "=" + value + "\n")
		}
	}
	return b.String()
}
