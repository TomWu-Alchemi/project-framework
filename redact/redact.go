package redact

import (
	"mime"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/TomWu-Alchemi/project-framework/internal/logutil"
	"github.com/bytedance/sonic"
)

// jsonLogAPI 是包级冻结一次的 sonic 解码 API：UseNumber 让大于 2^53 的整数
// round-trip 不丢精度（F-15），ValidateString 拒绝未转义控制字符与非法 UTF-8。
// 冻结后的 API 只读、并发安全可复用。
var jsonLogAPI = sonic.Config{UseNumber: true, ValidateString: true}.Froze()

// BodyInput 描述待脱敏的 HTTP 请求体或响应体及其完整性/编码元数据。
type BodyInput struct {
	Body            string
	OriginalLen     int
	ContentType     string
	ContentEncoding string
	Uncompressed    bool
	Truncated       bool
	ReadErr         bool
}

// SanitizeURL 清理 URL 中的 userinfo、敏感 Query 参数及 fragment。
// policy 为 noop 时原样返回；不可解析时 fail-closed 返回占位符。
func (p *Policy) SanitizeURL(rawURL string) string {
	p = Effective(p)
	if rawURL == "" || p.noop {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return Placeholder(len(rawURL))
	}
	changed := false
	if u.User != nil {
		u.User = nil
		changed = true
	}
	if u.RawQuery != "" {
		sanitizedQuery := p.RedactQuery(u.RawQuery)
		if sanitizedQuery != u.RawQuery {
			u.RawQuery = sanitizedQuery
			changed = true
		}
	}
	if u.Fragment != "" || u.RawFragment != "" || strings.ContainsRune(rawURL, '#') {
		u.Fragment = ""
		u.RawFragment = ""
		changed = true
	}
	if !changed {
		return rawURL
	}
	return u.String()
}

// RedactQuery 对 URL 查询串执行脱敏。不可解析时 fail-closed 返回占位符。
func (p *Policy) RedactQuery(raw string) string {
	p = Effective(p)
	if raw == "" || p.noop {
		return raw
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return Placeholder(len(raw))
	}
	if len(p.fields) == 0 {
		return raw
	}
	changed := false
	for k, vs := range values {
		if !p.IsSensitiveField(k) {
			continue
		}
		for i := range vs {
			vs[i] = MaskedFieldValue
		}
		changed = true
	}
	if !changed {
		return raw
	}
	return values.Encode()
}

// RedactJSON 对 JSON 文本执行严格整段校验与敏感键脱敏，保留 >2^53 大整数精度。
// 非法 JSON、含尾随垃圾或序列化失败时 fail-closed 返回占位符。
func (p *Policy) RedactJSON(body string) string {
	p = Effective(p)
	if body == "" || p.noop {
		return body
	}
	out, ok := p.redactJSONStrict(body)
	if !ok {
		return Placeholder(len(body))
	}
	return out
}

// RedactForm 对 application/x-www-form-urlencoded 文本执行严格键值校验与脱敏。
// 遇到缺 '=' 或不可解码的百分比转义时 fail-closed 返回占位符。
func (p *Policy) RedactForm(body string) string {
	p = Effective(p)
	if body == "" || p.noop {
		return body
	}
	out, ok := p.redactFormStrict(body)
	if !ok {
		return Placeholder(len(body))
	}
	return out
}

// RedactBody 按统一媒体类型分派器对 HTTP 请求/响应体脱敏，并在所有非占位路径执行
// 统一文本兜底断言。返回 (脱敏后的日志文本, 是否已输出占位符)。
func (p *Policy) RedactBody(in BodyInput) (string, bool) {
	p = Effective(p)
	if in.Body == "" && !in.Truncated && !in.ReadErr {
		return "", false
	}
	if p.noop {
		return in.Body, false
	}
	origLen := max(in.OriginalLen, len(in.Body))

	// 残缺载荷（读体失败或已截断）一律 fail-closed 占位，禁止送入解析器。
	if in.ReadErr || in.Truncated {
		return Placeholder(origLen), true
	}

	// 仍处于压缩态的载荷直接占位；若 http.Transport 已自动解压（Uncompressed=true），
	// Body 已为明文，继续按实际 Content-Type 走脱敏与兜底扫描。
	if !in.Uncompressed && in.ContentEncoding != "" && !strings.EqualFold(in.ContentEncoding, "identity") {
		return Placeholder(origLen), true
	}

	mediaType, _, err := mime.ParseMediaType(in.ContentType)
	if err != nil || !strings.ContainsRune(mediaType, '/') {
		return Placeholder(origLen), true
	}

	var result string
	switch {
	case isJSONMediaType(mediaType):
		out, ok := p.redactJSONStrict(in.Body)
		if !ok {
			return Placeholder(origLen), true
		}
		result = out
	case mediaType == "application/x-www-form-urlencoded":
		out, ok := p.redactFormStrict(in.Body)
		if !ok {
			return Placeholder(origLen), true
		}
		result = out
	default:
		// 未识别媒体类型（multipart/form-data、text/* 等）保留原文，交由下方统一兜底断言。
		result = in.Body
	}

	// 统一兜底断言覆盖所有非占位路径（含声明类型与实际内容不符场景）。
	if p.HasUnmaskedSensitiveValue(result) {
		return Placeholder(origLen), true
	}
	return result, false
}

// RedactNATSData 按统一安全策略处理 NATS RPC 请求 Data，返回 (日志字节, 是否截断, 原始字节数)。
func (p *Policy) RedactNATSData(data []byte, allowRawUnparsed bool) ([]byte, bool, int) {
	p = Effective(p)
	size := len(data)
	if size == 0 {
		return data, false, 0
	}
	if size > logutil.MaxLogBytes {
		if p.noop && allowRawUnparsed {
			return logutil.TruncateBytes(data)
		}
		return []byte(Placeholder(size)), true, size
	}
	if p.noop && allowRawUnparsed {
		return data, false, size
	}

	raw := string(data)
	if out, ok := p.redactJSONStrict(raw); ok {
		if !p.noop && p.HasUnmaskedSensitiveValue(out) {
			return []byte(Placeholder(size)), false, size
		}
		if len(out) > logutil.MaxLogBytes {
			return []byte(out[:logutil.MaxLogBytes]), true, size
		}
		return []byte(out), false, size
	}

	if !allowRawUnparsed {
		return []byte(Placeholder(size)), false, size
	}
	if !p.noop && p.HasUnmaskedSensitiveValue(raw) {
		return []byte(Placeholder(size)), false, size
	}
	return data, false, size
}

func isJSONMediaType(mediaType string) bool {
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

func (p *Policy) redactJSONStrict(body string) (string, bool) {
	if body == "" {
		return "", true
	}
	// sonic ValidateString 会把非法 UTF-8 替换为 U+FFFD 而非报错，须前置校验 UTF-8。
	if !utf8.ValidString(body) {
		return "", false
	}
	var v any
	if err := jsonLogAPI.UnmarshalFromString(body, &v); err != nil {
		return "", false
	}
	if len(p.fields) == 0 {
		return body, true
	}
	p.maskJSONValue(v)
	filtered, err := jsonLogAPI.MarshalToString(v)
	if err != nil {
		return "", false
	}
	return filtered, true
}

func (p *Policy) maskJSONValue(v any) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if p.IsSensitiveField(k) {
				x[k] = MaskedFieldValue
				continue
			}
			p.maskJSONValue(child)
		}
	case []any:
		for _, child := range x {
			p.maskJSONValue(child)
		}
	}
}

func (p *Policy) redactFormStrict(body string) (string, bool) {
	// 与 Go 标准库 url.ParseQuery 保持一致，拒绝未转义分号分隔符。
	if strings.ContainsRune(body, ';') {
		return "", false
	}
	// 在按表单拆分前拒绝 UTF-8 BOM 与 JSON 形态载荷（对象/数组/引号字符串，含残缺 JSON）。
	if trimmed := strings.TrimSpace(body); trimmed != "" {
		if strings.HasPrefix(trimmed, "\ufeff") {
			return "", false
		}
		switch trimmed[0] {
		case '{', '[', '"':
			return "", false
		}
	}
	var b strings.Builder
	b.Grow(len(body))
	first := true
	hasPair := false
	for part := range strings.SplitSeq(body, "&") {
		if !first {
			b.WriteByte('&')
		}
		first = false
		if part == "" {
			continue
		}
		key, val, found := strings.Cut(part, "=")
		if !found {
			return "", false
		}
		decodedKey, err := url.QueryUnescape(key)
		if err != nil {
			return "", false
		}
		if _, err := url.QueryUnescape(val); err != nil {
			return "", false
		}
		hasPair = true
		if p.IsSensitiveField(decodedKey) {
			b.WriteString(key)
			b.WriteByte('=')
			b.WriteString(MaskedFieldValue)
			continue
		}
		b.WriteString(part)
	}
	if !hasPair {
		return "", false
	}
	return b.String(), true
}
