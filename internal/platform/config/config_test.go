package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadReadsSecretFiles(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "jwt")
	pwFile := filepath.Join(dir, "pg")
	_ = os.WriteFile(keyFile, []byte("k123456789012345678901234567890123\n"), 0o400)
	_ = os.WriteFile(pwFile, []byte("p@ss'word\n"), 0o400)

	t.Setenv("PG_DSN", "postgres://c2@postgres:5432/c2?sslmode=disable")
	t.Setenv("PG_PASSWORD_FILE", pwFile)
	t.Setenv("JWT_KEY_FILE", keyFile)

	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if string(c.JWTKey) != "k123456789012345678901234567890123" {
		t.Fatalf("jwt key = %q", c.JWTKey)
	}
	if !strings.Contains(c.PGDSN, "c2:p%40ss%27word@postgres") {
		t.Fatalf("dsn = %q", c.PGDSN)
	}
}

func TestLoadValidates(t *testing.T) {
	t.Setenv("PG_DSN", "")
	t.Setenv("JWT_KEY", "short")
	t.Setenv("COOKIE_SECURE", "false")
	_, err := Load()
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"PG_DSN", "JWT_KEY", "COOKIE_SECURE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

func TestWithPasswordKeyValue(t *testing.T) {
	got := withPassword("host=pg user=c2 dbname=c2", `a'b`)
	if got != `host=pg user=c2 dbname=c2 password='a\'b'` {
		t.Fatal(got)
	}
}
