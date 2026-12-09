package mail

// D7a (mailstore ingest) needs these private helpers of the package.

// LossyUTF8 is a lossy UTF-8 conversion: each maximal invalid subsequence becomes one U+FFFD.
func LossyUTF8(bytes []byte) string { return lossyUTF8(bytes) }

// ToLowercase is full Unicode lower-casing (Go's strings.ToLower plus the U+0130 and final sigma rules).
func ToLowercase(s string) string { return parseToLowercase(s) }
