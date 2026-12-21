package sfu

import (
	"sync"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

var running sync.Map // *db.Database -> *SFU

// Of is the SFU this server runs for database, or nil.
func Of(database *db.Database) *SFU {
	if s, ok := running.Load(database); ok {
		return s.(*SFU)
	}
	return nil
}

// Install makes s the SFU of database (nil: none).
func Install(database *db.Database, s *SFU) {
	if s == nil {
		running.Delete(database)
		return
	}
	running.Store(database, s)
}
