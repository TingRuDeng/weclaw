package observability

import (
	"strings"
	"testing"
)

func TestSanitizeTextRedactsQuotedJSONCredentials(t *testing.T) {
	secret := "super-secret-value"
	got := SanitizeText(`{"access_token":"` + secret + `","authorization":"Bearer ` + secret + `"}`)

	if strings.Contains(got, secret) {
		t.Fatalf("SanitizeText leaked quoted JSON credential: %q", got)
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("SanitizeText result=%q, want redaction marker", got)
	}
}

func TestSanitizeTextRedactsCommonCredentialShapes(t *testing.T) {
	tests := []string{
		`app_secret=synthetic-app-secret`,
		`tenant_access_token: synthetic-tenant-token`,
		`OPENAI_API_KEY=sk-synthetic-token-123456`,
		`client_secret：synthetic-client-secret`,
		`authorization＝synthetic-authorization`,
		`Authorization: Basic dXNlcjpzeW50aGV0aWM=`,
		`Authorization: Token synthetic-bearer-token`,
		`Cookie: a=1; session=synthetic-cookie-val; HttpOnly`,
		`Set-Cookie: sid=synthetic-sid-val; Path=/`,
		`https://user:synthetic-password@example.com/path`,
		`postgres://admin:synthetic-pgpass@db.internal:5432/app`,
		`redis://:synthetic-redispass@127.0.0.1:6379/0`,
		`amqp://user:synthetic-amqppw@mq.internal/vhost`,
		`t-g104synthetic12345678901234`,
		`-----BEGIN PRIVATE KEY----- synthetic-key -----END PRIVATE KEY-----`,
		`-----BEGIN RSA PRIVATE KEY----- synthetic-truncated-key-without-footer`,
	}
	for _, input := range tests {
		got := SanitizeText(input)
		if strings.Contains(got, "synthetic") || strings.Contains(got, "dXNlcjp") || strings.Contains(got, "t-g104") {
			t.Errorf("SanitizeText leaked credential shape %q as %q", input, got)
		}
	}
}

func TestSanitizeProtocolJSONRedactsSensitiveSuffixKeys(t *testing.T) {
	raw := []byte(`{"client_secret":"s1","app_secret":"s2","db_password":"s3","openai_api_key":"s4","session_cookie":"s5","private_key":"s6","nested":{"user_passwd":"s7"}}`)
	got := sanitizeProtocolJSON(raw)
	for _, secret := range []string{"s1", "s2", "s3", "s4", "s5", "s6", "s7"} {
		if strings.Contains(got, secret) {
			t.Fatalf("sanitizeProtocolJSON leaked %q in %s", secret, got)
		}
	}
}

func TestSanitizeTextRedactsCamelCaseSensitiveKeys(t *testing.T) {
	secrets := map[string]string{
		"accessToken":     "REAL_ACCESS_TOKEN",
		"refreshToken":    "REAL_REFRESH_TOKEN",
		"appSecret":       "REAL_APP_SECRET",
		"apiKey":          "REAL_API_KEY",
		"apiToken":        "REAL_API_TOKEN",
		"privateKey":      "REAL_PRIVATE_KEY",
		"clientSecret":    "REAL_CLIENT_SECRET",
		"signature":       "REAL_SIGNATURE",
		"x-amz-signature": "REAL_AMZ_SIGNATURE",
	}
	for key, secret := range secrets {
		got := SanitizeText(key + "=" + secret)
		if strings.Contains(got, secret) || !strings.Contains(got, "[REDACTED]") {
			t.Fatalf("SanitizeText(%q)=%q, want camelCase/signature redaction", key, got)
		}
	}
}

func TestSanitizeTextRedactsEscapedJSONAssignments(t *testing.T) {
	got := SanitizeText(`{\"app_secret\":\"REAL_ESCAPED_SECRET\",\"refreshToken\":\"REAL_ESCAPED_TOKEN\"}`)
	for _, secret := range []string{"REAL_ESCAPED_SECRET", "REAL_ESCAPED_TOKEN"} {
		if strings.Contains(got, secret) {
			t.Fatalf("escaped JSON credential leaked: %q", got)
		}
	}
}

func TestSanitizeTextRedactsURLQueryCredentials(t *testing.T) {
	got := SanitizeText("GET https://example.com/callback?access_token=REAL_QUERY_TOKEN&state=ok#signature=REAL_QUERY_SIGNATURE&x-amz-signature=REAL_AMZ_SIGNATURE")
	for _, secret := range []string{"REAL_QUERY_TOKEN", "REAL_QUERY_SIGNATURE", "REAL_AMZ_SIGNATURE"} {
		if strings.Contains(got, secret) {
			t.Fatalf("URL query credential leaked: %q", got)
		}
	}
	if !strings.Contains(got, "state=ok") {
		t.Fatalf("ordinary query parameter was over-redacted: %q", got)
	}
}

func TestSanitizeTextKeepsOrdinaryTokenWords(t *testing.T) {
	input := "tokenize the text; signature_count=5; tokenizer ready"
	if got := SanitizeText(input); got != input {
		t.Fatalf("SanitizeText(%q)=%q, want ordinary words unchanged", input, got)
	}
}

func TestNormalizeSensitiveKeyHandlesUppercaseAndAcronymBoundaries(t *testing.T) {
	cases := map[string]string{
		"OPENAI_API_KEY":  "openai_api_key",
		"APP_SECRET":      "app_secret",
		"API_TOKEN":       "api_token",
		"X_AMZ_SIGNATURE": "x_amz_signature",
		"refreshToken":    "refresh_token",
		"APIKey":          "api_key",
		"HTTPSToken":      "https_token",
		"oauth2Token":     "oauth2_token",
		"tokenize":        "tokenize",
		"signature_count": "signature_count",
		"MAX_TOKEN_COUNT": "max_token_count",
		"SIGNATURE_COUNT": "signature_count",
	}
	for input, want := range cases {
		if got := normalizeSensitiveKey(input); got != want {
			t.Fatalf("normalizeSensitiveKey(%q)=%q, want %q", input, got, want)
		}
	}
}

func TestSanitizeTextRedactsUppercaseAndAcronymKeysWithOpaqueValues(t *testing.T) {
	secret := "opaque_secret_value_123"
	for _, key := range []string{"OPENAI_API_KEY", "APP_SECRET", "API_TOKEN", "X_AMZ_SIGNATURE", "APIKey", "HTTPSToken"} {
		got := SanitizeText(key + "=" + secret)
		if strings.Contains(got, secret) || !strings.Contains(got, "[REDACTED]") {
			t.Fatalf("SanitizeText(%q)=%q, want uppercase/acronym redaction", key, got)
		}
	}
}

func TestSanitizeProtocolJSONRedactsUppercaseAndAcronymKeysWithOpaqueValues(t *testing.T) {
	secret := "opaque_secret_value_123"
	raw := []byte(`{"OPENAI_API_KEY":"opaque_secret_value_123","APP_SECRET":"opaque_secret_value_123","API_TOKEN":"opaque_secret_value_123","X_AMZ_SIGNATURE":"opaque_secret_value_123","APIKey":"opaque_secret_value_123","HTTPSToken":"opaque_secret_value_123","MAX_TOKEN_COUNT":100,"SIGNATURE_COUNT":3}`)
	got := sanitizeProtocolJSON(raw)
	if strings.Contains(got, secret) {
		t.Fatalf("sanitizeProtocolJSON leaked opaque uppercase credential: %s", got)
	}
	for _, want := range []string{`"MAX_TOKEN_COUNT":100`, `"SIGNATURE_COUNT":3`} {
		if !strings.Contains(got, want) {
			t.Fatalf("sanitizeProtocolJSON over-redacted non-sensitive field %s in %s", want, got)
		}
	}
}

func TestSanitizeTextKeepsUppercaseNonSensitiveCounters(t *testing.T) {
	input := "MAX_TOKEN_COUNT=100; SIGNATURE_COUNT=3"
	if got := SanitizeText(input); got != input {
		t.Fatalf("SanitizeText(%q)=%q, want uppercase counters unchanged", input, got)
	}
}
