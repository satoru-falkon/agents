package fingerprint

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

var (
	lineRef = regexp.MustCompile(`:\d+`)              // path.go:118 → path.go
	hexTok  = regexp.MustCompile(`\b[0-9a-f]{12,}\b`) // long hashes
	spaces  = regexp.MustCompile(`\s+`)
)

func Normalize(hint string) string {
	s := strings.ToLower(hint)
	s = lineRef.ReplaceAllString(s, "")
	s = hexTok.ReplaceAllString(s, "")
	s = spaces.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func Compute(agent, category, path, hint string) string {
	h := sha256.Sum256([]byte(agent + "\x1f" + category + "\x1f" + path + "\x1f" + Normalize(hint)))
	return hex.EncodeToString(h[:])
}
