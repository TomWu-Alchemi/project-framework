// Package redact 提供统一的、可配置的日志脱敏引擎，供 logger（入站 HTTP）、
// httpclient（出站 HTTP DAL）与 rpc（NATS RPC）共享同一套只读不可变策略。
package redact

import (
	"fmt"
	"net/textproto"
	"strings"
)

const (
	// FilteredHeaderValue 是敏感 Header 掩码后写入日志的字面量。
	FilteredHeaderValue = "[FILTERED]"
	// MaskedFieldValue 是敏感 Query / Form / JSON 字段掩码后写入日志的字面量。
	MaskedFieldValue = "******"
)

var (
	defaultSensitiveHeaders = []string{
		"Authorization",
		"Cookie",
		"Set-Cookie",
		"X-Api-Key",
		"Proxy-Authorization",
		"Www-Authenticate",
	}
	defaultSensitiveFields = []string{
		"password",
	}

	defaultPolicy = mustCompileDefault()
)

// Config 控制日志脱敏规则。零值表示启用框架默认安全基线。
type Config struct {
	// DisableDefault 为 true 时清空框架内置的默认敏感 Header 与默认敏感字段，
	// 仅对显式配置的条目脱敏。
	DisableDefault bool

	// ExtraHeaders 追加需要脱敏的 HTTP / RPC Header 名（大小写不敏感，编译期按
	// textproto.CanonicalMIMEHeaderKey 规范化）。命中后值替换为 "[FILTERED]"。
	ExtraHeaders []string

	// ExtraFields 追加需要脱敏的结构化字段名（大小写不敏感），作用于 Query、Form、
	// JSON（含嵌套对象与数组）。命中后值替换为 "******"。
	ExtraFields []string

	// FallbackFields 控制非占位路径的文本兜底扫描范围（区分 nil 与空切片）：
	//   - nil（省略）：继承全部生效的敏感字段（默认基线 + ExtraFields，若 DisableDefault 则仅 ExtraFields）；
	//   - []string{}（显式空切片）：关闭文本兜底扫描；
	//   - 非空切片：仅对这些字段执行文本兜底扫描，避免将高频短词带入纯文本扫描。
	FallbackFields []string
}

// Policy 是编译后的只读、并发安全脱敏策略，可在多个适配器间共享复用。
type Policy struct {
	headers           map[string]struct{}
	fields            map[string]struct{}
	asciiFields       []string      // 小集合（len(fields) <= 8）纯 ASCII 键零分配遍历用（已小写去重）
	fallbackFirstMask [2]uint64     // 兜底字段首字节 ASCII 位图，供单遍边界扫描快速过滤
	fallbackByFirst   [128][]string // 按兜底字段首字节分桶的候选列表
	fallbackMinLen    int           // 兜底字段最短长度（>= 2）；0 表示未启用兜底扫描
	noop              bool
}

func mustCompileDefault() *Policy {
	p, err := Compile(Config{})
	if err != nil {
		panic(fmt.Sprintf("redact: compile default policy failed: %v", err))
	}
	return p
}

// DefaultPolicy 返回预编译的框架默认安全基线策略。
func DefaultPolicy() *Policy {
	return defaultPolicy
}

// Effective 返回实际生效的策略：p 为 nil 时回退到 DefaultPolicy()。
func Effective(p *Policy) *Policy {
	if p == nil {
		return defaultPolicy
	}
	return p
}

// Compile 校验并编译脱敏策略。返回的 *Policy 只读且并发安全。
func Compile(cfg Config) (*Policy, error) {
	headers := make(map[string]struct{})
	fields := make(map[string]struct{})
	var rawEffectiveFields []string

	addField := func(name string) {
		rawEffectiveFields = append(rawEffectiveFields, name)
		lower := strings.ToLower(name)
		fields[lower] = struct{}{}
	}

	if !cfg.DisableDefault {
		for _, h := range defaultSensitiveHeaders {
			headers[h] = struct{}{}
		}
		for _, f := range defaultSensitiveFields {
			addField(f)
		}
	}

	for _, raw := range cfg.ExtraHeaders {
		if strings.TrimSpace(raw) == "" {
			return nil, fmt.Errorf("redact: extra header name must not be blank")
		}
		if !isValidHeaderToken(raw) {
			return nil, fmt.Errorf("redact: invalid header name %q", raw)
		}
		headers[textproto.CanonicalMIMEHeaderKey(raw)] = struct{}{}
	}

	for _, raw := range cfg.ExtraFields {
		if strings.TrimSpace(raw) == "" {
			return nil, fmt.Errorf("redact: extra field name must not be blank")
		}
		addField(raw)
	}

	var asciiFields []string
	if len(fields) <= 8 {
		for k := range fields {
			if isASCII(k) {
				asciiFields = append(asciiFields, k)
			}
		}
	}

	var rawFallback []string
	switch {
	case cfg.FallbackFields == nil:
		// 使用规范化前的原始字段名校验兜底约束，避免非 ASCII 字符（如 'K'）经 ToLower 绕过校验。
		rawFallback = rawEffectiveFields
	case len(cfg.FallbackFields) == 0:
		rawFallback = nil
	default:
		for _, raw := range cfg.FallbackFields {
			if strings.TrimSpace(raw) == "" {
				return nil, fmt.Errorf("redact: fallback field name must not be blank")
			}
		}
		rawFallback = cfg.FallbackFields
	}

	var (
		fallbackFirstMask [2]uint64
		fallbackByFirst   [128][]string
		fallbackMinLen    int
	)
	if len(rawFallback) > 0 {
		seen := make(map[string]struct{}, len(rawFallback))
		for _, raw := range rawFallback {
			if !isPrintableASCII(raw) {
				return nil, fmt.Errorf("redact: fallback field %q must be printable ASCII", raw)
			}
			if len(raw) < 2 {
				return nil, fmt.Errorf("redact: fallback field %q must have length >= 2", raw)
			}
			lower := strings.ToLower(raw)
			if _, ok := seen[lower]; ok {
				continue
			}
			seen[lower] = struct{}{}
			first := lower[0]
			fallbackFirstMask[first>>6] |= 1 << (first & 63)
			fallbackByFirst[first] = append(fallbackByFirst[first], lower)
			if fallbackMinLen == 0 || len(lower) < fallbackMinLen {
				fallbackMinLen = len(lower)
			}
		}
	}

	return &Policy{
		headers:           headers,
		fields:            fields,
		asciiFields:       asciiFields,
		fallbackFirstMask: fallbackFirstMask,
		fallbackByFirst:   fallbackByFirst,
		fallbackMinLen:    fallbackMinLen,
		noop:              len(headers) == 0 && len(fields) == 0 && fallbackMinLen == 0,
	}, nil
}

// Placeholder 返回标准 fail-closed 占位符字面量。
func Placeholder(originalLen int) string {
	if originalLen < 0 {
		originalLen = 0
	}
	return fmt.Sprintf("[filtered len=%d]", originalLen)
}

// IsNoop 报告策略是否完全禁用（敏感 Header、结构化字段与兜底字段均为空）。
func (p *Policy) IsNoop() bool {
	return Effective(p).noop
}

// IsSensitiveHeader 判定 Header 名是否命中脱敏策略（大小写不敏感）。
// 对已经规范化（canonical）的键走零分配快速路径。
func (p *Policy) IsSensitiveHeader(name string) bool {
	p = Effective(p)
	if len(p.headers) == 0 || name == "" {
		return false
	}
	if !isCanonicalHeaderKey(name) {
		name = textproto.CanonicalMIMEHeaderKey(name)
	}
	_, ok := p.headers[name]
	return ok
}

// IsSensitiveField 判定结构化字段名是否命中脱敏策略（大小写不敏感，统一按 strings.ToLower 语义）。
func (p *Policy) IsSensitiveField(name string) bool {
	p = Effective(p)
	if len(p.fields) == 0 || name == "" {
		return false
	}
	// 纯 ASCII 且小集合时走零分配快速路径，数学上与 strings.ToLower 后查 map 完全等价。
	if len(p.fields) <= 8 && isASCII(name) {
		for _, f := range p.asciiFields {
			if len(name) == len(f) && equalFoldLowerAt(name, 0, f) {
				return true
			}
		}
		return false
	}
	_, ok := p.fields[strings.ToLower(name)]
	return ok
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// isValidHeaderToken 按 RFC 9110 §5.6.2 校验 HTTP Header 名称 token。
func isValidHeaderToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isTokenChar(s[i]) {
			return false
		}
	}
	return true
}

func isTokenChar(c byte) bool {
	if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' {
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func isCanonicalHeaderKey(s string) bool {
	upper := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			return false
		}
		if upper && 'a' <= c && c <= 'z' {
			return false
		}
		if !upper && 'A' <= c && c <= 'Z' {
			return false
		}
		upper = c == '-'
	}
	return true
}
