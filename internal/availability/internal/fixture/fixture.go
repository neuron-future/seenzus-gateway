// Package fixture bridges synthetic adapter tests across package boundaries.
// Only availabilitytest, linked by test binaries, registers a predicate.
package fixture

var SyntheticRoot func(string) bool
