package redact

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/TomWu-Alchemi/project-framework/internal/logutil"
)

func TestCompile_ValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{name: "blank extra header empty", cfg: Config{ExtraHeaders: []string{""}}},
		{name: "blank extra header spaces", cfg: Config{ExtraHeaders: []string{"   "}}},
		{name: "blank extra header tabs", cfg: Config{ExtraHeaders: []string{"\t\n"}}},
		{name: "header with inner space", cfg: Config{ExtraHeaders: []string{"X Bad"}}},
		{name: "header with leading space", cfg: Config{ExtraHeaders: []string{" X-Foo"}}},
		{name: "header with trailing space", cfg: Config{ExtraHeaders: []string{"X-Foo "}}},
		{name: "header with colon", cfg: Config{ExtraHeaders: []string{"X:Foo"}}},
		{name: "header with slash", cfg: Config{ExtraHeaders: []string{"X/Foo"}}},
		{name: "header with parens", cfg: Config{ExtraHeaders: []string{"X(Foo)"}}},
		{name: "header with equals", cfg: Config{ExtraHeaders: []string{"X=Foo"}}},
		{name: "header with newline", cfg: Config{ExtraHeaders: []string{"X\nFoo"}}},
		{name: "header with NUL", cfg: Config{ExtraHeaders: []string{"X\x00Foo"}}},
		{name: "header with DEL", cfg: Config{ExtraHeaders: []string{"X\x7fFoo"}}},
		{name: "header with non-ASCII CJK", cfg: Config{ExtraHeaders: []string{"X-测试"}}},
		{name: "header with non-ASCII latin", cfg: Config{ExtraHeaders: []string{"X-é"}}},

		{name: "blank extra field empty", cfg: Config{ExtraFields: []string{""}}},
		{name: "blank extra field spaces", cfg: Config{ExtraFields: []string{"   "}}},
		{name: "blank extra field tabs", cfg: Config{ExtraFields: []string{"\t\r\n"}}},

		{name: "blank fallback field empty", cfg: Config{FallbackFields: []string{""}}},
		{name: "blank fallback field spaces", cfg: Config{FallbackFields: []string{"  "}}},
		{name: "blank fallback field tab", cfg: Config{FallbackFields: []string{"\t"}}},
		{name: "fallback field len < 2", cfg: Config{FallbackFields: []string{"x"}}},
		{name: "fallback field non-ASCII", cfg: Config{FallbackFields: []string{"密码"}}},
		{name: "fallback field NUL", cfg: Config{FallbackFields: []string{"ab\x00cd"}}},
		{name: "fallback field newline", cfg: Config{FallbackFields: []string{"ab\ncd"}}},
		{name: "fallback field DEL", cfg: Config{FallbackFields: []string{"ab\x7fcd"}}},

		{name: "inherited fallback len < 2 from extra field", cfg: Config{ExtraFields: []string{"a"}}},
		{name: "inherited fallback non-ASCII from extra field", cfg: Config{ExtraFields: []string{"密码"}}},
		{name: "inherited fallback non-ASCII Kelvin sign folding to ASCII", cfg: Config{ExtraFields: []string{"\u212aa"}}},
		{name: "inherited fallback control char from extra field", cfg: Config{ExtraFields: []string{"a\x01b"}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Compile(tc.cfg)
			if err == nil {
				t.Fatalf("Compile(%+v) unexpectedly succeeded: %+v", tc.cfg, p)
			}
			if p != nil {
				t.Fatalf("Compile error must return nil Policy, got %+v", p)
			}
		})
	}
}

func TestCompile_ValidConfigurations(t *testing.T) {
	t.Run("all RFC 9110 token chars allowed in ExtraHeaders", func(t *testing.T) {
		hdr := "X-Custom_1.0!#$%&'*+^`|~"
		p, err := Compile(Config{ExtraHeaders: []string{hdr}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !p.IsSensitiveHeader(hdr) || !p.IsSensitiveHeader(strings.ToLower(hdr)) {
			t.Fatalf("expected %q to be sensitive", hdr)
		}
	})

	t.Run("non-ASCII or short ExtraFields allowed when FallbackFields overrides", func(t *testing.T) {
		for _, fallback := range [][]string{{}, {"secret"}} {
			p, err := Compile(Config{
				ExtraFields:    []string{"a", "密码"},
				FallbackFields: fallback,
			})
			if err != nil {
				t.Fatalf("Compile with fallback=%v failed: %v", fallback, err)
			}
			got := p.RedactJSON(`{"a":"sec1","密码":"sec2","keep":"ok"}`)
			if strings.Contains(got, "sec1") || strings.Contains(got, "sec2") || !strings.Contains(got, `"keep":"ok"`) {
				t.Fatalf("short/non-ASCII structured fields not redacted: %s", got)
			}
		}
	})
}

func TestCompile_FallbackFieldsTriStateAndDisableDefault(t *testing.T) {
	t.Run("nil FallbackFields inherits default plus ExtraFields", func(t *testing.T) {
		p, err := Compile(Config{ExtraFields: []string{"token"}})
		if err != nil {
			t.Fatal(err)
		}
		if p.IsNoop() {
			t.Fatal("policy must not be noop")
		}
		if !p.HasUnmaskedSensitiveValue("password=p1") || !p.HasUnmaskedSensitiveValue("token=t1") {
			t.Fatal("nil FallbackFields must inherit password and ExtraFields")
		}
	})

	t.Run("nil FallbackFields with DisableDefault inherits only ExtraFields", func(t *testing.T) {
		p, err := Compile(Config{
			DisableDefault: true,
			ExtraFields:    []string{"token"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if p.IsNoop() {
			t.Fatal("policy with ExtraFields must not be noop")
		}
		if p.IsSensitiveHeader("Authorization") {
			t.Fatal("DisableDefault must clear default headers")
		}
		if p.IsSensitiveField("password") {
			t.Fatal("DisableDefault must clear default fields")
		}
		if p.HasUnmaskedSensitiveValue("password=p1") {
			t.Fatal("DisableDefault must not fallback-scan password")
		}
		if !p.HasUnmaskedSensitiveValue("token=t1") {
			t.Fatal("DisableDefault + ExtraFields must fallback-scan token")
		}
	})

	t.Run("empty slice FallbackFields disables fallback only, keeping structured redaction", func(t *testing.T) {
		p, err := Compile(Config{
			FallbackFields: []string{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if p.IsNoop() {
			t.Fatal("policy with default headers/fields must not be noop when FallbackFields=[]string{}")
		}
		if p.HasUnmaskedSensitiveValue("password=PLAIN-SECRET") {
			t.Fatal("FallbackFields=[]string{} must disable HasUnmaskedSensitiveValue")
		}
		// 未识别媒体类型保留原文。
		txt, ph := p.RedactBody(BodyInput{Body: "password=PLAIN-SECRET", ContentType: "text/plain"})
		if ph || txt != "password=PLAIN-SECRET" {
			t.Fatalf("text/plain should remain verbatim when fallback disabled: got=%q ph=%v", txt, ph)
		}
		// 结构化 JSON / Query / Header 与 fail-closed 占位依然生效。
		if !p.IsSensitiveHeader("Authorization") {
			t.Fatal("Authorization must still be filtered")
		}
		js, ph := p.RedactBody(BodyInput{Body: `{"password":"JSON-SECRET","k":"v"}`, ContentType: "application/json"})
		if ph || strings.Contains(js, "JSON-SECRET") || !strings.Contains(js, `"password":"******"`) {
			t.Fatalf("structured JSON must still be masked: got=%q ph=%v", js, ph)
		}
		bad, ph := p.RedactBody(BodyInput{Body: `{"password":"BAD-SECRET",`, ContentType: "application/json"})
		if !ph || bad != Placeholder(len(`{"password":"BAD-SECRET",`)) {
			t.Fatalf("invalid JSON must still fail closed: got=%q ph=%v", bad, ph)
		}
	})

	t.Run("explicit non-empty FallbackFields limits fallback scope", func(t *testing.T) {
		p, err := Compile(Config{
			ExtraFields:    []string{"id", "secret_val"},
			FallbackFields: []string{"secret_val"},
		})
		if err != nil {
			t.Fatal(err)
		}
		// 结构化路径仍脱敏 id 和 password。
		js := p.RedactJSON(`{"id":"123","password":"pw","secret_val":"sv","ok":"keep"}`)
		if strings.Contains(js, "123") || strings.Contains(js, "pw") || strings.Contains(js, "sv") || !strings.Contains(js, `"ok":"keep"`) {
			t.Fatalf("structured fields should all be masked: %s", js)
		}
		// 文本兜底仅扫描 secret_val，不被 id / password 触发。
		if p.HasUnmaskedSensitiveValue("id=123&password=pw") {
			t.Fatal("fallback must not scan fields outside explicit FallbackFields")
		}
		if !p.HasUnmaskedSensitiveValue("secret_val=sv") {
			t.Fatal("explicit FallbackFields entry must be scanned")
		}
	})

	t.Run("DisableDefault with only FallbackFields does NOT trigger noop", func(t *testing.T) {
		p, err := Compile(Config{
			DisableDefault: true,
			FallbackFields: []string{"secret_val"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if p.IsNoop() {
			t.Fatal("policy with non-empty FallbackFields must NOT be noop")
		}
		if p.IsSensitiveHeader("Authorization") || p.IsSensitiveField("password") {
			t.Fatal("default baseline should still be cleared")
		}
		if !p.HasUnmaskedSensitiveValue("secret_val=RAW") {
			t.Fatal("fallback scan must still execute")
		}
		out, ph := p.RedactBody(BodyInput{Body: "secret_val=RAW", ContentType: "text/plain"})
		if !ph || out != Placeholder(len("secret_val=RAW")) {
			t.Fatalf("RedactBody text/plain must placeholder fallback match: out=%q ph=%v", out, ph)
		}
		// application/json 因 fieldList 为空不改写，但随后统一兜底断言仍应捕获 secret_val 并占位。
		outJSON, phJSON := p.RedactBody(BodyInput{Body: `{"secret_val":"RAW"}`, ContentType: "application/json"})
		if !phJSON || outJSON != Placeholder(len(`{"secret_val":"RAW"}`)) {
			t.Fatalf("RedactBody json must still trigger fallback placeholder: out=%q ph=%v", outJSON, phJSON)
		}
	})

	t.Run("DisableDefault empty becomes noop", func(t *testing.T) {
		p, err := Compile(Config{DisableDefault: true})
		if err != nil {
			t.Fatal(err)
		}
		if !p.IsNoop() {
			t.Fatal("empty DisableDefault config must be noop")
		}
		if p.IsSensitiveHeader("Authorization") || p.IsSensitiveField("password") {
			t.Fatal("noop must not mark defaults sensitive")
		}
		if p.HasUnmaskedSensitiveValue("password=sec") {
			t.Fatal("noop must not scan fallback")
		}
		const raw = `{"password":"sec"}`
		if p.RedactJSON(raw) != raw {
			t.Fatal("noop RedactJSON must pass through")
		}
		if out, ph := p.RedactBody(BodyInput{Body: "password=sec", ContentType: ""}); ph || out != "password=sec" {
			t.Fatalf("noop RedactBody must pass through: out=%q ph=%v", out, ph)
		}
		const rawURL = "https://u:p@example.com/x?password=sec#frag"
		if p.SanitizeURL(rawURL) != rawURL {
			t.Fatal("noop SanitizeURL must pass through")
		}
	})
}

func TestPolicy_HeaderAndFieldLookup(t *testing.T) {
	// DefaultPolicy & nil Effective
	for _, p := range []*Policy{nil, DefaultPolicy()} {
		for _, h := range []string{"Authorization", "authorization", "X-API-Key", "x-api-key", "Cookie", "Set-Cookie", "Proxy-Authorization", "WWW-Authenticate"} {
			if !p.IsSensitiveHeader(h) {
				t.Errorf("expected default sensitive header %q", h)
			}
		}
		if p.IsSensitiveHeader("") || p.IsSensitiveHeader("X-Trace-Id") {
			t.Error("unexpected sensitive header")
		}
		if !p.IsSensitiveField("Password") || p.IsSensitiveField("") || p.IsSensitiveField("username") {
			t.Error("unexpected IsSensitiveField result")
		}
	}

	// > 8 fields exercises map lookup branch in IsSensitiveField
	manyFields := []string{"f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9", "f10"}
	p, err := Compile(Config{ExtraFields: manyFields})
	if err != nil {
		t.Fatal(err)
	}
	if !p.IsSensitiveField("F10") || !p.IsSensitiveField("PASSWORD") || p.IsSensitiveField("f11") {
		t.Fatal("map lookup branch (>8 fields) failed")
	}

	// Unicode exact spelling (e.g. İ) must behave identically for small (<=8) and large (>8) policies.
	smallUni, err := Compile(Config{DisableDefault: true, ExtraFields: []string{"İ"}, FallbackFields: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	largeUni, err := Compile(Config{
		DisableDefault: true,
		ExtraFields:    append([]string{"İ"}, manyFields...),
		FallbackFields: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !smallUni.IsSensitiveField("İ") || !largeUni.IsSensitiveField("İ") {
		t.Fatal("Unicode field İ must match consistently across small and large policies")
	}
}

func TestPolicy_OverlappingFields(t *testing.T) {
	t.Run("token and access_token", func(t *testing.T) {
		p, err := Compile(Config{ExtraFields: []string{"token", "access_token"}})
		if err != nil {
			t.Fatal(err)
		}
		js := p.RedactJSON(`{"token":"t1","access_token":"t2","token_type":"bearer","my_token":"keep"}`)
		if strings.Contains(js, "t1") || strings.Contains(js, "t2") {
			t.Fatalf("token/access_token leaked: %s", js)
		}
		if !strings.Contains(js, `"token_type":"bearer"`) || !strings.Contains(js, `"my_token":"keep"`) {
			t.Fatalf("non-matching sibling fields altered: %s", js)
		}

		safe := []string{
			"token_type=bearer",
			"my_token=keep",
			"my_access_token=keep",
			`{"token":"******","access_token":"******","token_type":"bearer"}`,
		}
		for _, s := range safe {
			if p.HasUnmaskedSensitiveValue(s) {
				t.Errorf("must NOT flag safe input %q", s)
			}
		}

		unsafe := []string{
			"access_token=sec",
			"token=sec",
			"token=******&access_token=sec",
			"access_token=******&token=sec",
			"my_access_token=ok&token=sec",
			`{"access_token":"sec"}`,
			`{"token":"sec"}`,
		}
		for _, s := range unsafe {
			if !p.HasUnmaskedSensitiveValue(s) {
				t.Errorf("must flag unsafe input %q", s)
			}
		}
	})

	t.Run("password and word", func(t *testing.T) {
		p, err := Compile(Config{ExtraFields: []string{"word"}})
		if err != nil {
			t.Fatal(err)
		}
		js := p.RedactJSON(`{"password":"s1","word":"s2","keyword":"keep"}`)
		if strings.Contains(js, "s1") || strings.Contains(js, "s2") || !strings.Contains(js, `"keyword":"keep"`) {
			t.Fatalf("unexpected RedactJSON result: %s", js)
		}

		safe := []string{
			`{"password":"******","word":"******","keyword":"keep"}`,
			"password=******",
			"keywords=abc&word_count=5",
			"keyword: abc",
		}
		for _, s := range safe {
			if p.HasUnmaskedSensitiveValue(s) {
				t.Errorf("must NOT flag safe input %q", s)
			}
		}

		unsafe := []string{
			"password=******&word=sec",
			"word=******&password=sec",
			"word: sec",
			`{word:"sec"}`,
			`{"password":"sec"}`,
		}
		for _, s := range unsafe {
			if !p.HasUnmaskedSensitiveValue(s) {
				t.Errorf("must flag unsafe input %q", s)
			}
		}

		// 仅配置 word 时，password 结尾包含 word 但受前边界保护不应误判。
		onlyWord, err := Compile(Config{DisableDefault: true, ExtraFields: []string{"word"}})
		if err != nil {
			t.Fatal(err)
		}
		if onlyWord.HasUnmaskedSensitiveValue("password=sec") {
			t.Fatal("word must not match suffix of password=sec")
		}
		if !onlyWord.HasUnmaskedSensitiveValue("password=sec&word=sec2") {
			t.Fatal("word after password must still be detected")
		}
	})
}

func TestPolicy_NullLiteralBoundary(t *testing.T) {
	p := DefaultPolicy()

	safe := []string{
		`{"password":null}`,
		`{"password": null}`,
		`{"password":null,"ok":1}`,
		"password: null",
		"password: null\r\n",
		"password: null, ok: 1",
		"password: null&ok=1",
		"password: null;ok=1",
	}
	for _, s := range safe {
		if p.HasUnmaskedSensitiveValue(s) {
			t.Errorf("exact null literal must be treated as empty/safe: %q", s)
		}
	}

	unsafe := []string{
		"password: nullable",
		"password: null123",
		"{password:nullable}",
		"{password:null_val}",
		`{"password":"null"}`,
		`{"password":"nullable"}`,
		`{"password":"null123"}`,
		"password=null",
		"password: NULL",
	}
	for _, s := range unsafe {
		if !p.HasUnmaskedSensitiveValue(s) {
			t.Errorf("non-null value starting with null must trigger placeholder: %q", s)
		}
	}
}

func TestPolicy_RedactJSON_StrictAndBigInt(t *testing.T) {
	p := DefaultPolicy()

	t.Run("big integers preserved across >2^53 and uint64", func(t *testing.T) {
		in := `{"id":9007199254740993,"neg":-9007199254740993,"uid":18446744073709551615,"password":"sec","arr":[{"password":"arr-sec","big":9007199254740995}]}`
		got := p.RedactJSON(in)
		for _, want := range []string{`9007199254740993`, `-9007199254740993`, `18446744073709551615`, `9007199254740995`} {
			if !strings.Contains(got, want) {
				t.Fatalf("big int %s lost precision or missing in %s", want, got)
			}
		}
		if strings.Contains(got, "sec") || strings.Contains(got, "arr-sec") {
			t.Fatalf("password leaked: %s", got)
		}
	})

	t.Run("trailing garbage and invalid JSON fail closed", func(t *testing.T) {
		badInputs := []string{
			`{"a":1}{"password":"sec"}`,
			`{"a":1} trailing`,
			`[1,2] {"password":"sec"}`,
			`{"password":"sec",`,
			`{"password":"sec"}   "extra"`,
			"{\"password\":\"sec\",\"msg\":\"line1\nline2\"}",
			"{\"a\":\"\x00\"}",
			string([]byte("{\"password\":\"sec\",\"bad\":\"\xff\xfe\"}")),
		}
		for _, raw := range badInputs {
			got := p.RedactJSON(raw)
			if got != Placeholder(len(raw)) {
				t.Fatalf("RedactJSON(%q) = %q, want %q", raw, got, Placeholder(len(raw)))
			}
			if strings.Contains(got, "sec") || strings.Contains(got, "trailing") {
				t.Fatalf("RedactJSON echoed invalid input: %q", got)
			}
		}
		if p.RedactJSON("") != "" {
			t.Fatal("empty JSON must return empty string")
		}
	})
}

func TestPolicy_RedactForm_Strict(t *testing.T) {
	p, err := Compile(Config{ExtraFields: []string{"token"}})
	if err != nil {
		t.Fatal(err)
	}

	got := p.RedactForm("user=alice&pass%77ord=sec1&TOKEN=sec2&&keep=v%201")
	want := "user=alice&pass%77ord=******&TOKEN=******&&keep=v%201"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if p.RedactForm("") != "" {
		t.Fatal("empty form must return empty string")
	}

	invalid := []string{
		"password=sec&broken",
		"broken&password=sec",
		"password=%ZZ&ok=1",
		"pass%ZZ=sec&ok=1",
		"user=alice;password=sec",
		`{"password":"sec=1"}`,
		`[{"password":"sec=1"}]`,
		"&",
		"&&&",
	}
	for _, raw := range invalid {
		got := p.RedactForm(raw)
		if got != Placeholder(len(raw)) {
			t.Fatalf("RedactForm(%q) = %q, want %q", raw, got, Placeholder(len(raw)))
		}
		if strings.Contains(got, "sec") || strings.Contains(got, "broken") || strings.Contains(got, "%ZZ") {
			t.Fatalf("RedactForm leaked invalid raw text: %q", got)
		}
	}

	// With FallbackFields disabled, raw semicolons and mislabeled JSON containing '=' must still fail closed.
	noFB, err := Compile(Config{FallbackFields: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"user=alice;password=sec", `{"password":"sec=1"}`, `[{"password":"sec=1"}]`, `[{"password":"sample=1"`, `"password=sec"`, "\ufeff" + `{"password":"sec=1"}`} {
		got, ph := noFB.RedactBody(BodyInput{Body: raw, ContentType: "application/x-www-form-urlencoded"})
		if !ph || got != Placeholder(len(raw)) {
			t.Fatalf("no-fallback form RedactBody(%q) = (%q, %v), want placeholder", raw, got, ph)
		}
	}
}

func TestPolicy_SanitizeURL(t *testing.T) {
	p, err := Compile(Config{ExtraFields: []string{"token"}})
	if err != nil {
		t.Fatal(err)
	}

	got := p.SanitizeURL("https://alice:user-secret@api.example.com/v1/login?password=q1&token=q2&page=3#frag-secret")
	for _, leak := range []string{"alice", "user-secret", "q1", "q2", "frag-secret", "#"} {
		if strings.Contains(got, leak) {
			t.Fatalf("SanitizeURL leaked %q: %s", leak, got)
		}
	}
	if !strings.Contains(got, "page=3") || !strings.HasPrefix(got, "https://api.example.com/v1/login?") {
		t.Fatalf("unexpected SanitizeURL output: %q", got)
	}

	if gotBare := p.SanitizeURL("https://alice@example.com/p#"); gotBare != "https://example.com/p" {
		t.Fatalf("bare userinfo/# not stripped: %q", gotBare)
	}

	unparseable := "http://[::1]:badport/cb?password=sec"
	if gotBad := p.SanitizeURL(unparseable); gotBad != Placeholder(len(unparseable)) {
		t.Fatalf("unparseable URL got %q, want %q", gotBad, Placeholder(len(unparseable)))
	}

	if p.SanitizeURL("") != "" {
		t.Fatal("empty URL must return empty string")
	}

	noop, err := Compile(Config{DisableDefault: true})
	if err != nil {
		t.Fatal(err)
	}
	raw := "https://alice:user-secret@example.com/p?password=sec#frag"
	if noop.SanitizeURL(raw) != raw {
		t.Fatalf("noop SanitizeURL altered URL: %q", noop.SanitizeURL(raw))
	}

	// Header-only and fallback-only policies must still validate malformed queries.
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{name: "header-only", cfg: Config{DisableDefault: true, ExtraHeaders: []string{"Authorization"}}},
		{name: "fallback-only", cfg: Config{DisableDefault: true, FallbackFields: []string{"secret"}}},
	} {
		t.Run(tc.name+" malformed query fails closed", func(t *testing.T) {
			pol, err := Compile(tc.cfg)
			if err != nil {
				t.Fatal(err)
			}
			badQuery := "a=%ZZ&secret=123"
			if got := pol.RedactQuery(badQuery); got != Placeholder(len(badQuery)) {
				t.Fatalf("RedactQuery(%q) = %q, want %q", badQuery, got, Placeholder(len(badQuery)))
			}
			sanURL := pol.SanitizeURL("https://example.com/p?" + badQuery)
			if strings.Contains(sanURL, "123") || !strings.Contains(sanURL, Placeholder(len(badQuery))) {
				t.Fatalf("SanitizeURL did not fail closed on malformed query: %q", sanURL)
			}
		})
	}
}

func TestPolicy_RedactBody_AllBranches(t *testing.T) {
	p, err := Compile(Config{ExtraFields: []string{"detail_secret"}})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("json and +json media types", func(t *testing.T) {
		for _, ct := range []string{
			"application/json",
			"application/json; charset=utf-8",
			"application/problem+json",
			"application/problem+json; charset=utf-8",
			"application/vnd.api+json",
		} {
			body := `{"title":"bad","password":"s1","detail_secret":"s2","id":9007199254740993}`
			got, ph := p.RedactBody(BodyInput{Body: body, ContentType: ct})
			if ph {
				t.Fatalf("%s unexpectedly placeholdered: %s", ct, got)
			}
			if strings.Contains(got, "s1") || strings.Contains(got, "s2") {
				t.Fatalf("%s leaked secret: %s", ct, got)
			}
			if !strings.Contains(got, "9007199254740993") || !strings.Contains(got, `"title":"bad"`) {
				t.Fatalf("%s altered non-sensitive data: %s", ct, got)
			}
		}
	})

	t.Run("form and mismatched content-type", func(t *testing.T) {
		got, ph := p.RedactBody(BodyInput{
			Body:        "user=alice&password=fsec",
			ContentType: "application/x-www-form-urlencoded; charset=utf-8",
		})
		if ph || got != "user=alice&password=******" {
			t.Fatalf("valid form unexpected: got=%q ph=%v", got, ph)
		}

		// 声明 form 但实际为 JSON，兜底扫描命中并占位。
		mismatch := `{"password":"fsec"}`
		got, ph = p.RedactBody(BodyInput{
			Body:        mismatch,
			ContentType: "application/x-www-form-urlencoded",
		})
		if !ph || got != Placeholder(len(mismatch)) {
			t.Fatalf("form mismatch must fail closed: got=%q ph=%v", got, ph)
		}
	})

	t.Run("compression vs auto-decompressed", func(t *testing.T) {
		raw := `{"password":"gzsec","ok":1}`
		for _, enc := range []string{"gzip", "br", "zstd"} {
			got, ph := p.RedactBody(BodyInput{
				Body:            raw,
				ContentType:     "application/json",
				ContentEncoding: enc,
				Uncompressed:    false,
			})
			if !ph || got != Placeholder(len(raw)) {
				t.Fatalf("encoded %q must fail closed: got=%q ph=%v", enc, got, ph)
			}
		}

		// Uncompressed=true (http.Transport auto-decompressed gzip)
		got, ph := p.RedactBody(BodyInput{
			Body:            raw,
			ContentType:     "application/json",
			ContentEncoding: "gzip",
			Uncompressed:    true,
		})
		if ph || strings.Contains(got, "gzsec") || !strings.Contains(got, `"password":"******"`) {
			t.Fatalf("Uncompressed=true must redact normally: got=%q ph=%v", got, ph)
		}

		// Content-Encoding: identity treated as plaintext
		got, ph = p.RedactBody(BodyInput{
			Body:            raw,
			ContentType:     "application/json",
			ContentEncoding: "Identity",
		})
		if ph || strings.Contains(got, "gzsec") || !strings.Contains(got, `"password":"******"`) {
			t.Fatalf("identity encoding must redact normally: got=%q ph=%v", got, ph)
		}
	})

	t.Run("truncated and readErr fail closed", func(t *testing.T) {
		prefix := `{"password":"PREFIX-SECRET"`
		got, ph := p.RedactBody(BodyInput{
			Body:        prefix,
			OriginalLen: 4096,
			ContentType: "application/json",
			Truncated:   true,
		})
		if !ph || got != Placeholder(4096) {
			t.Fatalf("Truncated=true got=%q ph=%v, want %q", got, ph, Placeholder(4096))
		}

		got, ph = p.RedactBody(BodyInput{
			Body:        prefix,
			OriginalLen: len(prefix),
			ContentType: "text/plain",
			ReadErr:     true,
		})
		if !ph || got != Placeholder(len(prefix)) || strings.Contains(got, "PREFIX-SECRET") {
			t.Fatalf("ReadErr=true leaked prefix or missed placeholder: got=%q ph=%v", got, ph)
		}
	})

	t.Run("missing or invalid Content-Type fails closed", func(t *testing.T) {
		raw := `{"password":"ctsec"}`
		for _, ct := range []string{"", "application/", "not a media type", "json"} {
			got, ph := p.RedactBody(BodyInput{Body: raw, ContentType: ct})
			if !ph || got != Placeholder(len(raw)) {
				t.Fatalf("Content-Type=%q got=%q ph=%v", ct, got, ph)
			}
		}
		noFB, err := Compile(Config{FallbackFields: []string{}})
		if err != nil {
			t.Fatal(err)
		}
		if got, ph := noFB.RedactBody(BodyInput{Body: raw, ContentType: "json"}); !ph || got != Placeholder(len(raw)) {
			t.Fatalf("bare Content-Type token with fallback disabled got=(%q,%v), want placeholder", got, ph)
		}
	})

	t.Run("empty body handling", func(t *testing.T) {
		if got, ph := p.RedactBody(BodyInput{}); ph || got != "" {
			t.Fatalf("empty non-error body got=%q ph=%v", got, ph)
		}
		if got, ph := p.RedactBody(BodyInput{Truncated: true}); !ph || got != Placeholder(0) {
			t.Fatalf("empty truncated body got=%q ph=%v", got, ph)
		}
	})
}

func TestPolicy_RedactNATSData(t *testing.T) {
	p := DefaultPolicy()

	t.Run("empty data", func(t *testing.T) {
		out, trunc, size := p.RedactNATSData(nil, false)
		if len(out) != 0 || trunc || size != 0 {
			t.Fatalf("got out=%q trunc=%v size=%d", out, trunc, size)
		}
	})

	t.Run("over MaxLogBytes branches", func(t *testing.T) {
		big := bytes.Repeat([]byte("a"), logutil.MaxLogBytes+128)
		bigCopy := bytes.Clone(big)

		out, trunc, size := p.RedactNATSData(big, true)
		if !trunc || size != len(big) || string(out) != Placeholder(len(big)) {
			t.Fatalf("non-noop over max: out=%q trunc=%v size=%d", out, trunc, size)
		}

		noop, err := Compile(Config{DisableDefault: true})
		if err != nil {
			t.Fatal(err)
		}
		// noop + allowRawUnparsed=false -> still placeholder
		outNoRaw, trunc, size := noop.RedactNATSData(big, false)
		if !trunc || size != len(big) || string(outNoRaw) != Placeholder(len(big)) {
			t.Fatalf("noop+noRaw over max: out=%q trunc=%v size=%d", outNoRaw, trunc, size)
		}
		// noop + allowRawUnparsed=true -> prefix truncated & cloned
		outRaw, trunc, size := noop.RedactNATSData(big, true)
		if !trunc || size != len(big) || len(outRaw) != logutil.MaxLogBytes {
			t.Fatalf("noop+raw over max: len=%d trunc=%v size=%d", len(outRaw), trunc, size)
		}
		outRaw[0] = 'z'
		if !bytes.Equal(big, bigCopy) {
			t.Fatal("RedactNATSData must clone truncated slice and not alias input")
		}
	})

	t.Run("JSON trailing garbage, unescaped control chars, and post-redaction expansion cap", func(t *testing.T) {
		trailing := []byte(`{"a":1}{"password":"sec"}`)
		out, trunc, size := p.RedactNATSData(trailing, true)
		if trunc || size != len(trailing) || string(out) != Placeholder(len(trailing)) {
			t.Fatalf("trailing JSON with secret must fail closed: out=%q trunc=%v size=%d", out, trunc, size)
		}

		ctrlJSON := []byte("{\"password\":\"sec\",\"note\":\"a\nb\"}")
		outCtrl, truncCtrl, sizeCtrl := p.RedactNATSData(ctrlJSON, false)
		if truncCtrl || sizeCtrl != len(ctrlJSON) || string(outCtrl) != Placeholder(len(ctrlJSON)) {
			t.Fatalf("unescaped control char JSON must fail closed: out=%q trunc=%v size=%d", outCtrl, truncCtrl, sizeCtrl)
		}

		// Invalid UTF-8 JSON must fail closed even under a header-only policy with AllowRawUnparsedData=false.
		headerOnly, err := Compile(Config{DisableDefault: true, ExtraHeaders: []string{"Authorization"}})
		if err != nil {
			t.Fatal(err)
		}
		badUTF8 := []byte("{\"a\":\"\xff\xfe\"}")
		outUTF8, truncUTF8, sizeUTF8 := headerOnly.RedactNATSData(badUTF8, false)
		if truncUTF8 || sizeUTF8 != len(badUTF8) || string(outUTF8) != Placeholder(len(badUTF8)) {
			t.Fatalf("invalid UTF-8 NATS JSON must fail closed: out=%q trunc=%v size=%d", outUTF8, truncUTF8, sizeUTF8)
		}

		// Input under 256KiB whose masked values ("******") expand past 256KiB must be capped.
		elem := `{"password":"a"}`
		// Each elem is 16 bytes -> 21 bytes after masking (+5 bytes); 14000 elems => 238001 bytes -> 308001 bytes.
		var sb strings.Builder
		sb.WriteByte('[')
		for i := range 14000 {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(elem)
		}
		sb.WriteByte(']')
		raw := []byte(sb.String())
		if len(raw) >= logutil.MaxLogBytes {
			t.Fatalf("fixture must be < MaxLogBytes, got %d", len(raw))
		}
		outExp, truncExp, sizeExp := p.RedactNATSData(raw, false)
		if !truncExp || len(outExp) != logutil.MaxLogBytes || sizeExp != len(raw) {
			t.Fatalf("expanded NATS output not capped: len=%d trunc=%v size=%d (orig=%d)", len(outExp), truncExp, sizeExp, len(raw))
		}
	})
}

func TestPolicy_ConcurrentReuse(t *testing.T) {
	p, err := Compile(Config{
		ExtraHeaders: []string{"X-Internal-Token"},
		ExtraFields:  []string{"token", "access_token", "secret_code"},
	})
	if err != nil {
		t.Fatal(err)
	}

	const (
		goroutines = 8
		iterations = 100
	)
	errs := make(chan string, goroutines*iterations)
	var wg sync.WaitGroup

	for g := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iterations {
				rawURL := fmt.Sprintf("https://u:sec%d@example.com/x?access_token=at%d&keep=1#f", id, i)
				sanURL := p.SanitizeURL(rawURL)
				if strings.Contains(sanURL, fmt.Sprintf("sec%d", id)) || strings.Contains(sanURL, fmt.Sprintf("at%d", i)) {
					errs <- fmt.Sprintf("SanitizeURL leak: %s", sanURL)
					return
				}
				if !p.IsSensitiveHeader("x-internal-token") || !p.IsSensitiveField("ACCESS_TOKEN") {
					errs <- "lookup mismatch"
					return
				}
				js := fmt.Sprintf(`{"id":9007199254740993,"password":"p%d","token":"t%d","access_token":"at%d"}`, id, i, i)
				redJS, ph := p.RedactBody(BodyInput{Body: js, ContentType: "application/json"})
				if ph || !strings.Contains(redJS, "9007199254740993") || strings.Contains(redJS, fmt.Sprintf("at%d", i)) {
					errs <- fmt.Sprintf("RedactBody mismatch: ph=%v out=%s", ph, redJS)
					return
				}
				natsOut, _, _ := p.RedactNATSData([]byte(js), false)
				if strings.Contains(string(natsOut), fmt.Sprintf("p%d", id)) {
					errs <- fmt.Sprintf("RedactNATSData leak: %s", natsOut)
					return
				}
				if !p.HasUnmaskedSensitiveValue("secret_code=boom") || p.HasUnmaskedSensitiveValue("secret_code=******") {
					errs <- "HasUnmaskedSensitiveValue mismatch"
					return
				}
			}
		}(g)
	}

	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
}
