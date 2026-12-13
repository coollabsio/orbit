package search

import "time"

// The tests assert typo corrections: a search waits for the vocabulary build instead of giving up after 400 ms.
func init() { vocabularyWait = time.Minute }
