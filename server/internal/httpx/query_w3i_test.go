package httpx

import (
	"reflect"
	"testing"
)

// ParseQuery splits only on '&' and never refuses a pair, so a data URL's ';' stays in its value.
func TestParseQueryLikeSerdeURLEncoded(t *testing.T) {
	got := ParseQuery("u=data:image/png;base64,AAA%2B&flag&a=1+2&b=%zz&&c=%E2%82%AC")
	want := map[string][]string{"u": {"data:image/png;base64,AAA+"}, "flag": {""}, "a": {"1 2"}, "b": {"%zz"},
		"c": {"€"}}
	if !reflect.DeepEqual(map[string][]string(got), want) {
		t.Fatalf("got %v", got)
	}
}
