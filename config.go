package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// LibrarySpec defines one configured model library root on disk.
type LibrarySpec struct {
	ID        string
	Name      string
	RootPath  string
	IsDefault bool
	ReadOnly  bool
}

// Config holds runtime settings, sourced from environment variables.
type Config struct {
	DBPath          string
	ListenAddrs     []string
	APITokens       map[string]struct{}
	RequireReadAuth bool
	Libraries       []LibrarySpec
	ScanInterval    time.Duration
	MaxUploadBytes  int64
	StorageType     string // "local" (in-place filesystem / ZFS)
}

func envStr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func loadConfig() Config {
	c := Config{
		DBPath:          envStr("DB_PATH", "./modelfold.db"),
		APITokens:       map[string]struct{}{},
		RequireReadAuth: strings.EqualFold(envStr("REQUIRE_READ_AUTH", "false"), "true"),
		ScanInterval:    5 * time.Minute,
		MaxUploadBytes:  512 << 20, // 512 MiB
		StorageType:     envStr("STORAGE_TYPE", "local"),
	}

	for _, a := range strings.Split(envStr("LISTEN_ADDR", "0.0.0.0:3215"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			c.ListenAddrs = append(c.ListenAddrs, a)
		}
	}

	for _, t := range strings.Split(envStr("API_TOKENS", ""), ",") {
		if t = strings.TrimSpace(t); t != "" {
			c.APITokens[t] = struct{}{}
		}
	}

	if v := envStr("SCAN_INTERVAL", ""); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			c.ScanInterval = d
		}
	}

	if v := envStr("MAX_UPLOAD_MB", ""); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			c.MaxUploadBytes = n << 20
		}
	}

	// LIBRARIES format (semicolon-separated so paths with colons/spaces are unambiguous):
	//   id|Name|/abs/path|flags   where flags is optional comma-separated: default,ro
	// Example:
	//   designs|My designs|/data/models/designs|ro;imports|Imports|/data/models/imports|default
	if raw := envStr("LIBRARIES", ""); raw != "" {
		c.Libraries = parseLibraries(raw)
	}

	return c
}

func parseLibraries(raw string) []LibrarySpec {
	var out []LibrarySpec
	for _, item := range strings.Split(raw, ";") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		parts := strings.Split(item, "|")
		if len(parts) < 3 {
			continue
		}
		spec := LibrarySpec{
			ID:       strings.TrimSpace(parts[0]),
			Name:     strings.TrimSpace(parts[1]),
			RootPath: filepath.Clean(strings.TrimSpace(parts[2])),
		}
		if len(parts) >= 4 {
			for _, f := range strings.Split(parts[3], ",") {
				switch strings.ToLower(strings.TrimSpace(f)) {
				case "default":
					spec.IsDefault = true
				case "ro", "readonly", "read-only":
					spec.ReadOnly = true
				}
			}
		}
		if spec.ID != "" && spec.RootPath != "" {
			if spec.Name == "" {
				spec.Name = spec.ID
			}
			out = append(out, spec)
		}
	}
	return out
}

func (c Config) validate() error {
	if len(c.ListenAddrs) == 0 {
		return fmt.Errorf("LISTEN_ADDR must specify at least one address")
	}
	if c.StorageType != "local" {
		return fmt.Errorf("unsupported STORAGE_TYPE %q (supported: local)", c.StorageType)
	}
	return nil
}

// newID generates a compact 12-character lowercase alphanumeric ID.
func newID() string {
	const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		var h [6]byte
		_, _ = rand.Read(h[:])
		return hex.EncodeToString(h[:])
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b[:])
}
