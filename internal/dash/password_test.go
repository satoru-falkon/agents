package dash

import "testing"

func TestHashVerifyRoundtrip(t *testing.T) {
	h, err := HashPassword("correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("correct-horse-battery", h) {
		t.Fatal("verify failed")
	}
	if VerifyPassword("wrong-password-here", h) {
		t.Fatal("wrong password verified")
	}
}

func TestHashRejectsShort(t *testing.T) {
	if _, err := HashPassword("short"); err == nil {
		t.Fatal("want error for <12 chars")
	}
}

func TestVerifyMalformed(t *testing.T) {
	for _, bad := range []string{"", "$argon2id$", "$argon2id$v=19$m=65536,t=1,p=4$!!$!!"} {
		if VerifyPassword("whatever-password", bad) {
			t.Fatalf("malformed %q verified", bad)
		}
	}
}
