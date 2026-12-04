package redact

import (
	"fmt"
	"strings"
	"testing"
)

var benchSink bool

var benchExtraFieldNames = []string{
	"token",
	"api_key",
	"secret_key",
	"access_token",
	"refresh_token",
	"client_secret",
	"private_key",
	"session_id",
	"auth_code",
	"passcode",
	"pin_code",
	"card_number",
	"cvv_code",
	"id_card",
	"phone_num",
	"email_addr",
	"bank_acct",
	"signature",
	"credential",
}

func makeBenchPolicy(b *testing.B, fieldCount int) (*Policy, string) {
	b.Helper()
	var extra []string
	lastField := "password"
	if fieldCount > 1 {
		extra = benchExtraFieldNames[:fieldCount-1]
		lastField = extra[len(extra)-1]
	}
	p, err := Compile(Config{ExtraFields: extra})
	if err != nil {
		b.Fatal(err)
	}
	return p, lastField
}

func makeBenchPayload(size int, hitField string) string {
	// 包含已掩码字段（"password":"******"）与词边界干扰项，模拟真实大载荷的兜底扫描开销。
	const chunk = `{"user":"alice","action":"query","password":"******","password_policy":"strict","token_type":"bearer","note":"regular payload body text"},`
	var sb strings.Builder
	sb.Grow(size)
	for sb.Len()+len(chunk) <= size {
		sb.WriteString(chunk)
	}
	for sb.Len() < size {
		sb.WriteByte('a')
	}
	raw := sb.String()
	if hitField == "" {
		return raw
	}

	// 按完整 chunk 边界定位载荷中部，避免切破原有 "password":"******" 而提前在首字段误命中。
	marker := fmt.Sprintf(`{"%s":"leak-secret"}`, hitField)
	midChunk := (size / len(chunk)) / 2
	insertAt := midChunk * len(chunk)
	for len(marker) < len(chunk) {
		marker += ","
	}
	if len(marker) > len(chunk) {
		return raw[:insertAt] + marker + raw[insertAt+len(marker):]
	}
	return raw[:insertAt] + marker + raw[insertAt+len(chunk):]
}

func BenchmarkHasUnmaskedSensitiveValue(b *testing.B) {
	fieldCounts := []int{1, 5, 20}
	payloadSizes := []struct {
		name string
		size int
	}{
		{name: "4KiB", size: 4 << 10},
		{name: "64KiB", size: 64 << 10},
		{name: "256KiB", size: 256 << 10},
	}

	for _, fields := range fieldCounts {
		p, lastField := makeBenchPolicy(b, fields)
		for _, sz := range payloadSizes {
			cases := []struct {
				name    string
				payload string
				want    bool
			}{
				{
					name:    "miss",
					payload: makeBenchPayload(sz.size, ""),
					want:    false,
				},
				{
					name:    "hit",
					payload: makeBenchPayload(sz.size, lastField),
					want:    true,
				},
			}
			for _, tc := range cases {
				name := fmt.Sprintf("fields=%d/size=%s/case=%s", fields, sz.name, tc.name)
				b.Run(name, func(b *testing.B) {
					if len(tc.payload) != sz.size {
						b.Fatalf("payload len=%d, want %d", len(tc.payload), sz.size)
					}
					if got := p.HasUnmaskedSensitiveValue(tc.payload); got != tc.want {
						b.Fatalf("setup mismatch: got=%v want=%v", got, tc.want)
					}
					b.SetBytes(int64(len(tc.payload)))
					b.ReportAllocs()
					b.ResetTimer()
					var sink bool
					for i := 0; i < b.N; i++ {
						sink = p.HasUnmaskedSensitiveValue(tc.payload)
					}
					benchSink = sink
				})
			}
		}
	}
}
