package media

import "context"

// SetStatusReader replaces the status read of the service (fault injection in tests).
func SetStatusReader(s *Service, f func(ctx context.Context, id string) (string, error)) {
	s.readStatus = f
}
