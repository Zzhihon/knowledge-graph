package plane

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxIDLength matches kg/plane/ids.py::MAX_LENGTH.
const MaxIDLength = 256

// ResourceKinds lists valid resource kind prefixes matching kg/plane/ids.py::KINDS.
var ResourceKinds = []string{
	"service", "egress", "artifact", "project", "session", "rule", "index",
}

var validKindSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(ResourceKinds))
	for _, k := range ResourceKinds {
		m[k] = struct{}{}
	}
	return m
}()

// CheckPart validates one colon-separated segment of a stable resource id.
func CheckPart(part string) error {
	if part == "" {
		return fmt.Errorf("资源 id 的分段不能为空：%q", part)
	}
	for _, r := range part {
		if r == ':' || unicode.IsSpace(r) || r <= 0x1f || r == 0x7f {
			return fmt.Errorf("资源 id 的分段不能含冒号、空白或控制字符：%q", part)
		}
	}
	return nil
}

// MakeID joins kind and local parts into a stable resource id, refusing invalid parts.
func MakeID(kind string, parts ...string) (string, error) {
	if _, ok := validKindSet[kind]; !ok {
		return "", fmt.Errorf("未知的资源类型 %q，可选：%s", kind, strings.Join(ResourceKinds, ", "))
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("资源 id 至少要有一段本地 id")
	}
	for _, p := range parts {
		if err := CheckPart(p); err != nil {
			return "", err
		}
	}
	rid := kind + ":" + strings.Join(parts, ":")
	if utf8.RuneCountInString(rid) > MaxIDLength {
		return "", fmt.Errorf("资源 id 超过 %d 字符", MaxIDLength)
	}
	return rid, nil
}

// ParseID splits a resource id into (kind, parts) and validates all rules.
func ParseID(rid string) (string, []string, error) {
	kind, rest, ok := strings.Cut(rid, ":")
	if !ok || rest == "" {
		return "", nil, fmt.Errorf("资源 id 不合规：%q", rid)
	}
	parts := strings.Split(rest, ":")
	rebuilt, err := MakeID(kind, parts...)
	if err != nil {
		return "", nil, err
	}
	if rebuilt != rid {
		return "", nil, fmt.Errorf("资源 id 不合规：%q", rid)
	}
	return kind, parts, nil
}

// IsValidID reports whether rid conforms to the stable resource id grammar.
func IsValidID(rid string) bool {
	_, _, err := ParseID(rid)
	return err == nil
}
