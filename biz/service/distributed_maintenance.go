package service

import (
	"context"
	"fmt"
	"time"
)

func (s *Service) CheckDistributedMaintenance(ctx context.Context, allowChecking bool) (bool, error) {
	if s.controlErr != nil {
		return false, s.controlErr
	}
	return s.control.Check(ctx, allowChecking)
}
func (s *Service) CloseDistributedControl() {
	if s.authLockout != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		s.authLockout.Close(closeCtx)
		cancel()
	}
	s.control.Close()
	if s.authRepository != nil {
		if db, e := s.authRepository.DB(); e == nil {
			_ = db.Close()
		}
	}
}

// CloseCache stops two-level cache Pub/Sub subscriptions and closes L1 caches.
// Must be called BEFORE closing the underlying Redis client.
func (s *Service) CloseCache(ctx context.Context) error {
	if s == nil || s.logic == nil || s.logic.cache == nil {
		return nil
	}
	return s.logic.cache.Close(ctx)
}

// CacheStats returns L1/L2 hit and cross-replica invalidation metrics.
func (s *Service) CacheStats() CacheStats {
	if s == nil || s.logic == nil || s.logic.cache == nil {
		return CacheStats{Mode: "db-only"}
	}
	return s.logic.cache.Stats()
}
func (s *Service) TrackDistributedRequest() func() { return s.control.Track() }
func (s *Service) DistributedInFlight() int64      { return s.control.InFlight() }

func (s *Service) sessionTokenHash(token string) string {
	if s.config != nil && s.config.Backup.Distributed.WebEnabled {
		return s.authorityTokenHash(token)
	}
	if s.config != nil && s.config.Backup.Distributed.Enabled {
		c := s.config.Backup.Distributed
		token = fmt.Sprintf("%s:s%d:%s", c.InstanceID, c.SessionGeneration, token)
	}
	return sessionTokenHash(token)
}
