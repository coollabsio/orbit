package tasks

// zz_d8a_b.go: store functions the public API's planning routes (D8a-B) need.

// ParseFieldKind is TaskFieldKind's FromStr: an unknown kind is an error.
func ParseFieldKind(text string) (TaskFieldKind, error) { return parseFieldKind(text) }
