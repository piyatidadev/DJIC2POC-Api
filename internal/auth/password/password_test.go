package password

import (
	"strings"
	"testing"
)

func TestHashVerify(t *testing.T) {
	h := Hasher{P: Fast}
	enc, err := h.Hash("s3cret-passw0rd")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(enc, "$argon2id$v=19$m=1024,t=1,p=1$") {
		t.Fatalf("format: %s", enc)
	}
	if ok, err := h.Verify("s3cret-passw0rd", enc); !ok || err != nil {
		t.Fatalf("verify good: %v %v", ok, err)
	}
	if ok, _ := h.Verify("s3cret-passw0rD", enc); ok {
		t.Fatal("verify bad password passed")
	}
	enc2, _ := h.Hash("s3cret-passw0rd")
	if enc == enc2 {
		t.Fatal("salt not random")
	}
}

func TestVerifyUsesStoredParams(t *testing.T) {
	enc, _ := Hasher{P: Fast}.Hash("pw-pw-pw-pw")
	if ok, err := (Hasher{P: Default}).Verify("pw-pw-pw-pw", enc); !ok || err != nil {
		t.Fatalf("old params should still verify: %v %v", ok, err)
	}
}

func TestVerifyMalformed(t *testing.T) {
	for _, s := range []string{"", "plain", "$argon2i$v=19$m=1,t=1,p=1$AA$AA", "$argon2id$v=19$m=x$AA$AA", "$argon2id$v=19$m=1024,t=1,p=1$!!$AA"} {
		if _, err := (Hasher{P: Fast}).Verify("x", s); err == nil {
			t.Errorf("%q: want error", s)
		}
	}
}
