package tasks

// FieldSpec reads a task field's stored kind and options_json for the workspace export (D10); false when either
// does not parse, as the export skips such a field.
func FieldSpec(kind, optionsJSON string) (TaskFieldKind, []TaskFieldOption, bool) {
	parsed, err := parseFieldKind(kind)
	if err != nil {
		return "", nil, false
	}
	options, err := parseOptions(optionsJSON)
	if err != nil {
		return "", nil, false
	}
	return parsed, options, true
}

// LiveValue is live_value for the workspace export (D10): options removed from the field are dropped; false when
// nothing is left.
func LiveValue(kind TaskFieldKind, options []TaskFieldOption, value any) (any, bool) {
	return liveValue(kind, options, value)
}
