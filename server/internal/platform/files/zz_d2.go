package files

// Mutations is the coordinator that the service's blob writes hold (D2: the workspace retention purge holds it,
// so a backup waits for the purge).
func (s *UploadService) Mutations() *AttachmentMutationCoordinator { return s.mutations }
