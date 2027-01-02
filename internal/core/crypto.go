package core

import (
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// ProductionBcryptCost is the bcrypt cost used in production binaries.
const ProductionBcryptCost = bcrypt.DefaultCost

// BcryptCost returns bcrypt.MinCost during `go test` runs so test suites do not
// spend minutes hashing passwords under -race, and ProductionBcryptCost in
// production binaries.
func BcryptCost() int {
	if testing.Testing() {
		return bcrypt.MinCost
	}
	return ProductionBcryptCost
}
