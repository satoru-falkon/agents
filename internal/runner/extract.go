package runner

import (
	"fmt"
	"strings"
)

const (
	JSONBegin  = "BEGIN_AGENTS_JSON"
	JSONEnd    = "END_AGENTS_JSON"
	SkillBegin = "BEGIN_AGENTS_SKILL"
	SkillEnd   = "END_AGENTS_SKILL"
)

// ExtractMarked returns the content of the LAST begin/end block, so models
// that draft and then revise are read at their final answer.
func ExtractMarked(raw, begin, end string) (string, error) {
	i := strings.LastIndex(raw, begin)
	if i < 0 {
		return "", fmt.Errorf("marker %s not found in output", begin)
	}
	rest := raw[i+len(begin):]
	j := strings.Index(rest, end)
	if j < 0 {
		return "", fmt.Errorf("marker %s not found after %s", end, begin)
	}
	return strings.TrimSpace(rest[:j]), nil
}

func ExtractJSON(raw string) ([]byte, error) {
	s, err := ExtractMarked(raw, JSONBegin, JSONEnd)
	if err != nil {
		return nil, err
	}
	return []byte(s), nil
}
