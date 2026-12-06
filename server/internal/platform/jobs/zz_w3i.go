package jobs

// Handles reports whether a handler is registered for the job kind named kind. The app's wiring test uses it to
// find scheduled kinds that no domain serves.
func (w *Worker) Handles(kind string) bool {
	_, ok := w.handlers[kind]
	return ok
}
