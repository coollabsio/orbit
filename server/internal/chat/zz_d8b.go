package chat

// CleanRequestURL cleans the request URL of an outgoing webhook (D8b): the trimmed URL, or false
// when it is not https on a public host (development also takes http and local hosts).
func CleanRequestURL(url string, development bool) (string, bool) {
	cleaned, err := cleanRequestURL(url, development)
	return cleaned, err == nil
}
