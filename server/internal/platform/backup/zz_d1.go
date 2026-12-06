package backup

// AppVersion is the app version this service writes into backups (D1 reads it for /api/v1/auth/options).
func (s *Service) AppVersion() string { return s.appVersion }
