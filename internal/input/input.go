// Package input validates Git commit identifiers.
package input

import "regexp"

var commitPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// Commit reports whether value is a 40-character hexadecimal Git object
// identifier.
//
// Callers use Commit to validate commit SHAs before querying repository
// history or comparing revision strings.
//
// Example: full 40-character hexadecimal strings return true, while short
// prefixes or non-hex strings return false.
//
//	valid := input.Commit("0123456789abcdef0123456789abcdef01234567")
//	short := input.Commit("0123456")
//	fmt.Println(valid, short) // true false
func Commit(value string) bool { return commitPattern.MatchString(value) }
