package core

import (
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestBcryptCost(t *testing.T) {
	if ProductionBcryptCost != bcrypt.DefaultCost {
		t.Fatalf("ProductionBcryptCost = %d, want %d", ProductionBcryptCost, bcrypt.DefaultCost)
	}
	if ProductionBcryptCost < 10 {
		t.Fatalf("ProductionBcryptCost = %d, must be >= 10", ProductionBcryptCost)
	}
	if got := BcryptCost(); got != bcrypt.MinCost {
		t.Fatalf("BcryptCost() under go test = %d, want %d", got, bcrypt.MinCost)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("test-passphrase"), BcryptCost())
	if err != nil {
		t.Fatalf("GenerateFromPassword: %v", err)
	}
	if err := bcrypt.CompareHashAndPassword(hash, []byte("test-passphrase")); err != nil {
		t.Fatalf("CompareHashAndPassword: %v", err)
	}
}
