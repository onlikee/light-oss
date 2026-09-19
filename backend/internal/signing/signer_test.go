package signing

import (
	"bytes"
	"testing"
)

func TestSignerRoundTripAndTamperDetection(t *testing.T) {
	signer := NewSigner("secret")
	want := []byte(`{ "method": "GET", "object_key": "a.txt" }`)
	token := signer.Sign(want)
	got, err := signer.Verify(token)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("claims = %+v, want %+v", got, want)
	}
	if _, err := signer.Verify(token + "x"); err == nil {
		t.Fatal("tampered token must be rejected")
	}
}
