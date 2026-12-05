package export

import "strings"

// CSV of a database, with the same rules as @orbit/database/csv.ts: RFC 4180, UTF-8 with a BOM,
// CRLF line ends, a header row of property names, and a leading ' on text cells a spreadsheet app would run as a
// formula. Rendering a database's rows into records is the databases package's (database_csv).

// GuardCell is text with a leading ' when it starts with =, +, -, @, tab or CR and is not a number.
func GuardCell(text string, number bool) string {
	if !number && text != "" && strings.IndexByte("=+-@\t\r", text[0]) >= 0 {
		return "'" + text
	}
	return text
}

// ToCSV is records as CSV text; a field is quoted when it holds ", ",", ";" or a line break.
func ToCSV(records [][]string) string {
	var out strings.Builder
	out.WriteString("\ufeff")
	for _, record := range records {
		for i, text := range record {
			if i > 0 {
				out.WriteByte(',')
			}
			if strings.ContainsAny(text, "\",;\r\n") {
				out.WriteString(`"` + strings.ReplaceAll(text, `"`, `""`) + `"`)
			} else {
				out.WriteString(text)
			}
		}
		out.WriteString("\r\n")
	}
	return out.String()
}
