package update

import (
	"strings"
	"testing"
)

func TestHybridSignatureContextSeparation(t *testing.T) {
	priv, pub, err := GenerateHybridKeyPair()
	if err != nil {
		t.Fatalf("GenerateHybridKeyPair: %v", err)
	}
	payload := []byte(`{"schema_version":2,"generation":1}`)

	// Sign for registry catalog context.
	regSig, err := SignHybridWithContext(priv, RegistryCatalogSignatureContext, payload, "gen-1", "registry catalog")
	if err != nil {
		t.Fatalf("SignHybridWithContext: %v", err)
	}

	// Must verify with matching registry context.
	if _, _, err := VerifyHybridAnyWithContext([]string{pub.FormatPublicKey()}, RegistryCatalogSignatureContext, regSig, payload); err != nil {
		t.Fatalf("expected verification under registry context to pass: %v", err)
	}

	// Must FAIL under release context (no cross-domain signature reuse).
	if _, err := VerifyHybrid(pub.FormatPublicKey(), regSig, payload); err == nil || !strings.Contains(err.Error(), "context") {
		t.Fatalf("expected context mismatch error when verifying registry sig as release sig, got %v", err)
	}

	// Conversely, a release signature must FAIL under registry context.
	relSig, err := SignHybrid(priv, payload, "v0.9.0", "release")
	if err != nil {
		t.Fatalf("SignHybrid: %v", err)
	}
	if _, _, err := VerifyHybridAnyWithContext([]string{pub.FormatPublicKey()}, RegistryCatalogSignatureContext, relSig, payload); err == nil || !strings.Contains(err.Error(), "context") {
		t.Fatalf("expected context mismatch error when verifying release sig as registry sig, got %v", err)
	}
}
