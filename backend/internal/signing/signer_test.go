package signing

import "testing"

func TestSignerRoundTripAndTamperDetection(t *testing.T) {
	signer := NewSigner("secret")
	want := Claims{Version: TokenVersion, Operation: "object-download", Method: "GET", Bucket: "demo", ObjectKey: "a.txt", ExpiresAt: 123}
	token, err := signer.Sign(want)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	got, err := signer.Verify(token)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got != want {
		t.Fatalf("claims = %+v, want %+v", got, want)
	}
	if _, err := signer.Verify(token + "x"); err == nil {
		t.Fatal("tampered token must be rejected")
	}
}
