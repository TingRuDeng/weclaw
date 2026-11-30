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
