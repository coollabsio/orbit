package mcp

// LowerMaxImageBytes lowers the image limit of read_task_attachment until the test ends.
func LowerMaxImageBytes(cleanup func(func()), n int) {
	old := maxImageBytes
	maxImageBytes = n
	cleanup(func() { maxImageBytes = old })
}
