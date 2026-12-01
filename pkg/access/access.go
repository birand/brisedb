// Package access defines roles for normal TCP and HTTP clients.
package access

import (
	"crypto/subtle"
	"fmt"
	"os"
)

type Role uint8

const (
	None Role = iota
	Read
	Write
	Admin
)

// Tokens configures independent client credentials. Write includes read access,
// and Admin includes read and write access.
type Tokens struct {
	Read, Write, Admin string
}

func (t Tokens) Enabled() bool {
	return t.Read != "" || t.Write != "" || t.Admin != ""
}

func (t Tokens) Authenticate(token string) Role {
	for _, entry := range []struct {
		token string
		role  Role
	}{{t.Read, Read}, {t.Write, Write}, {t.Admin, Admin}} {
		if entry.token != "" && subtle.ConstantTimeCompare([]byte(entry.token), []byte(token)) == 1 {
			return entry.role
		}
	}
	return None
}

// ValidToken reports whether a token fits both line and HTTP authentication.
func ValidToken(token string) bool {
	if token == "" || len(token) > 4096 {
		return false
	}
	for i := 0; i < len(token); i++ {
		if token[i] < '!' || token[i] > '~' {
			return false
		}
	}
	return true
}

// FromEnv loads the client credentials and rejects reuse across roles or services.
func FromEnv() (Tokens, error) {
	var tokens Tokens
	seen := map[string]string{}
	for _, name := range []string{"BRISEDB_REPLICATION_TOKEN", "BRISEDB_VOLUME_TOKEN"} {
		if value := os.Getenv(name); value != "" {
			seen[value] = name
		}
	}
	for _, entry := range []struct {
		name string
		dest *string
	}{
		{"BRISEDB_READ_TOKEN", &tokens.Read},
		{"BRISEDB_WRITE_TOKEN", &tokens.Write},
		{"BRISEDB_ADMIN_TOKEN", &tokens.Admin},
	} {
		value := os.Getenv(entry.name)
		if value == "" {
			continue
		}
		if !ValidToken(value) {
			return Tokens{}, fmt.Errorf("%s must contain 1 to 4096 printable ASCII characters without spaces", entry.name)
		}
		if previous, exists := seen[value]; exists {
			return Tokens{}, fmt.Errorf("%s must differ from %s", entry.name, previous)
		}
		seen[value] = entry.name
		*entry.dest = value
	}
	return tokens, nil
}
