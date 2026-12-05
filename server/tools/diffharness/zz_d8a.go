package main

// zz_d8a.go is written by D8a: the public API's `version` of a doc or task is pages::revision, a hash of the
// stored version and updated_at, so it differs between the two sides of a replay. A large number under a version
// key is masked as a learned value (`<val:N>`, the same placeholder each time it comes back); small numbers are
// real versions and still compare.

import (
	"encoding/json"
	"strconv"
)

// revisionKeys are the JSON keys that hold a revision in public API responses and conflicts.
var revisionKeys = map[string]bool{"version": true, "expected_version": true, "current_version": true}

// minRevision: a revision is a 53-bit hash, so it is almost never below this; stored versions are.
const minRevision = 1_000_000_000

// revision masks number under a revision key; ok false leaves it to the other rules.
func (n *Normalizer) revision(key string, number json.Number) (string, bool) {
	value, err := strconv.ParseUint(number.String(), 10, 64)
	if !revisionKeys[key] || err != nil || value < minRevision {
		return "", false
	}
	n.learn(number.String())
	return n.values[number.String()], true
}
