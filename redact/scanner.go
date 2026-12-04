package redact

import "strings"

// HasUnmaskedSensitiveValue 判定待写日志的文本中是否仍残留未掩码的敏感字段值。
// 采用单遍词边界 + 首字节位图分桶扫描，零堆分配且避免随字段数重复遍历全文。
func (p *Policy) HasUnmaskedSensitiveValue(s string) bool {
	p = Effective(p)
	n := len(s)
	if p.fallbackMinLen == 0 || n <= p.fallbackMinLen {
		return false
	}
	prevToken := false
	limit := n - p.fallbackMinLen
	for i := 0; i < limit; i++ {
		b := s[i]
		if !prevToken {
			lb := lowerASCII(b)
			if lb < 128 && (p.fallbackFirstMask[lb>>6]&(1<<(lb&63))) != 0 {
				rem := n - i
				for _, key := range p.fallbackByFirst[lb] {
					m := len(key)
					if m >= rem || !equalFoldLowerAt(s, i+1, key[1:]) {
						continue
					}
					end := i + m
					if hasMultipartField(s, i, end) {
						return true
					}
					if val, ok := fieldValueAfter(s, end); ok && !isMaskedValue(val) {
						return true
					}
				}
			}
		}
		prevToken = isTokenByte(b)
	}
	return false
}

func equalFoldLowerAt(s string, i int, lowerTail string) bool {
	for j := 0; j < len(lowerTail); j++ {
		if lowerASCII(s[i+j]) != lowerTail[j] {
			return false
		}
	}
	return true
}

func lowerASCII(b byte) byte {
	if 'A' <= b && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func isTokenByte(b byte) bool {
	return b == '_' || '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

func isMaskedValue(val string) bool {
	return val == "" || val == MaskedFieldValue
}

func hasMultipartField(s string, i, end int) bool {
	if end < len(s) && (s[end] == '"' || s[end] == '\'') {
		j := end + 1
		for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
			j++
		}
		return j >= len(s) || s[j] == ';' || s[j] == '\r' || s[j] == '\n'
	}
	j := end
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	if j < len(s) && s[j] != ';' && s[j] != '\r' && s[j] != '\n' {
		return false
	}
	return hasMultipartNameEquals(s, i)
}

func hasMultipartNameEquals(s string, i int) bool {
	k := skipSpaceBack(s, i)
	if k == 0 || s[k-1] != '=' {
		return false
	}
	k--
	k = skipSpaceBack(s, k)
	if k < 4 || !strings.EqualFold(s[k-4:k], "name") {
		return false
	}
	return k-4 == 0 || !isTokenByte(s[k-5])
}

func fieldValueAfter(s string, pos int) (val string, ok bool) {
	i := pos
	switch {
	case i < len(s) && s[i] == '=':
		start := i + 1
		i = start
		for i < len(s) && s[i] != '&' {
			i++
		}
		return s[start:i], true
	case i < len(s) && (s[i] == '"' || s[i] == '\''):
		i++
		i = skipSpaceForward(s, i)
		if i >= len(s) || s[i] != ':' {
			return "", false
		}
		return valueAfterColon(s, i+1)
	}
	i = skipSpaceForward(s, i)
	if i < len(s) && s[i] == ':' {
		return valueAfterColon(s, i+1)
	}
	return "", false
}

func valueAfterColon(s string, i int) (string, bool) {
	i = skipSpaceForward(s, i)
	if i >= len(s) {
		return "", false
	}
	if s[i] == '"' || s[i] == '\'' {
		return quotedValue(s, i+1, s[i])
	}
	if isNullLiteral(s, i) {
		return "", false
	}
	return unquotedValue(s, i), true
}

// isNullLiteral 仅当 s[i:] 为完整的 "null" 字面量（后接串尾或值终止符）时返回 true，
// 避免把 "nullable" / "null123" 等非空取值误判为 null。
func isNullLiteral(s string, i int) bool {
	if !strings.HasPrefix(s[i:], "null") {
		return false
	}
	end := i + 4
	return end == len(s) || isValueTerminator(s[end])
}

func quotedValue(s string, start int, quote byte) (string, bool) {
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case quote:
			return s[start:i], true
		}
	}
	return s[start:], true
}

func unquotedValue(s string, i int) string {
	start := i
	for i < len(s) && !isValueTerminator(s[i]) {
		i++
	}
	return s[start:i]
}

func isValueTerminator(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', ',', '}', '&', ';':
		return true
	}
	return false
}

func skipSpaceForward(s string, i int) int {
	for i < len(s) && isJSONSpace(s[i]) {
		i++
	}
	return i
}

func skipSpaceBack(s string, i int) int {
	for i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
		i--
	}
	return i
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}
