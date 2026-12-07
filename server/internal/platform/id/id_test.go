package id

import "testing"

// Only the canonical lowercase text of a UUIDv7 parses: any other spelling would not
// match the TEXT stored in the database.
func TestParseAcceptsOnlyCanonicalV7(t *testing.T) {
	valid := New().String()
	if _, err := Parse(valid); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "x", "01A23DC1-8F8B-7427-81F0-DB1E118C7519", "01a23dc18f8b742781f0db1e118c7519",
		"{01a23dc1-8f8b-7427-81f0-db1e118c7519}", "01a23dc1-8f8b-4427-81f0-db1e118c7519"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}
